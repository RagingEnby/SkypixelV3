package status

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type fakePresence struct {
	closed   bool
	guilds   int
	err      error
	statuses []string
}

func (f *fakePresence) GatewayOpen() bool { return !f.closed }

func (f *fakePresence) SetCustomStatus(_ context.Context, text string) error {
	f.statuses = append(f.statuses, text)
	return f.err
}

func (f *fakePresence) GuildCount() int { return f.guilds }

type fakeRanks struct {
	cached     map[string]int64
	counts     map[string]int64
	countsErr  error
	countCalls int
}

func (f *fakeRanks) CachedRankCount(rank string) (int64, bool) {
	if f.cached == nil {
		return 0, false
	}
	return f.cached[rank], true
}

func (f *fakeRanks) RankCounts(context.Context) (map[string]int64, error) {
	f.countCalls++
	return f.counts, f.countsErr
}

func (f *fakeRanks) FormatRank(rank string) string {
	if rank == "staff" {
		return "[ዞ]"
	}
	return "[" + strings.ToUpper(rank) + "]"
}

type fakeItems struct {
	count   int64
	filters []any
}

func (f *fakeItems) CountDocuments(_ context.Context, filter any) (int64, error) {
	f.filters = append(f.filters, filter)
	return f.count, nil
}

type fakeNames map[string]string

func (f fakeNames) Name(itemID string) (string, error) {
	if name, ok := f[itemID]; ok {
		return name, nil
	}
	return "", fmt.Errorf("%q", itemID)
}

func newTracker(t *testing.T, presence *fakePresence, ranks *fakeRanks, items *fakeItems, logger *slog.Logger) *Tracker {
	t.Helper()
	tracker, err := New(Deps{Presence: presence, Ranks: ranks, Items: items, Names: fakeNames{"TEST_MEMENTO": "Test Memento"}, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return tracker
}

func last(presence *fakePresence) string {
	if len(presence.statuses) == 0 {
		return ""
	}
	return presence.statuses[len(presence.statuses)-1]
}

// test_rank_status_uses_cached_special_rank_lists,
// test_rank_status_handles_an_empty_special_rank,
// test_rank_status_uses_counts_without_a_fresh_rank_list,
// test_rank_status_shows_zero_for_a_rank_missing_from_counts
func TestRankStatus(t *testing.T) {
	tests := []struct {
		name       string
		ranks      *fakeRanks
		rank       string
		want       string
		countCalls int
	}{
		{"cached lists", &fakeRanks{cached: map[string]int64{"staff": 2}}, "staff", "Tracking 2 [ዞ] players", 0},
		{"empty cached rank", &fakeRanks{cached: map[string]int64{"staff": 0}}, "youtube", "Tracking 0 [YOUTUBE] players", 0},
		{"counts without lists", &fakeRanks{counts: map[string]int64{"staff": 3}}, "staff", "Tracking 3 [ዞ] players", 1},
		{"rank missing from counts", &fakeRanks{counts: map[string]int64{"staff": 3}}, "youtube", "Tracking 0 [YOUTUBE] players", 1},
		{"large count", &fakeRanks{cached: map[string]int64{"mcp": 1234567}}, "mcp", "Tracking 1,234,567 [MCP] players", 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			presence := &fakePresence{}
			tracker := newTracker(t, presence, test.ranks, &fakeItems{}, quiet)
			if err := tracker.rankStatus(context.Background(), test.rank); err != nil {
				t.Fatal(err)
			}
			if last(presence) != test.want || test.ranks.countCalls != test.countCalls {
				t.Fatalf("status = %q, count calls = %d", last(presence), test.ranks.countCalls)
			}
		})
	}
}

// test_rank_status_reports_rank_count_errors
func TestRankStatusReportsRankCountErrors(t *testing.T) {
	failure := errors.New("Timed out")
	tracker := newTracker(t, &fakePresence{}, &fakeRanks{countsErr: failure}, &fakeItems{}, quiet)
	if err := tracker.rankStatus(context.Background(), "staff"); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
}

// rankFailure fails the first rank count and answers later ones.
type rankFailure struct {
	fakeRanks
	failed bool
}

func (f *rankFailure) RankCounts(ctx context.Context) (map[string]int64, error) {
	if !f.failed {
		f.failed = true
		return nil, errors.New("OSError")
	}
	return f.fakeRanks.RankCounts(ctx)
}

// test_status_failure_does_not_stop_the_rotation
func TestStatusFailureDoesNotStopTheRotation(t *testing.T) {
	presence := &fakePresence{}
	ranks := &rankFailure{fakeRanks: fakeRanks{counts: map[string]int64{}}}
	tracker, err := New(Deps{Presence: presence, Ranks: ranks, Items: &fakeItems{}, Names: fakeNames{}, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	tracker.index = 2
	if _, err := tracker.Poll(context.Background()); err == nil {
		t.Fatal("the failed rank status did not report its error")
	}
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(presence.statuses, []string{"Tracking 0 [YOUTUBE] players"}) {
		t.Fatalf("statuses = %q", presence.statuses)
	}
	tracker.index = 15
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tracker.index != 0 {
		t.Fatalf("index = %d, want 0", tracker.index)
	}
	presence.statuses = nil
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(presence.statuses, []string{"In 0 servers"}) {
		t.Fatalf("statuses = %q", presence.statuses)
	}
}

func TestRotation(t *testing.T) {
	presence := &fakePresence{guilds: 1234}
	ranks := &fakeRanks{cached: map[string]int64{}}
	tracker := newTracker(t, presence, ranks, &fakeItems{count: 5}, quiet)
	for range statusCount + 1 {
		if _, err := tracker.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"In 1234 servers",
		"Made by @ragingenby",
		"Tracking 0 [ዞ] players",
		"Tracking 0 [YOUTUBE] players",
		"Tracking 0 [PIG_PLUS_PLUS_PLUS] players",
		"Tracking 0 [INNIT] players",
		"Tracking 0 [EVENTS] players",
		"Tracking 0 [MOJANG] players",
		"Tracking 0 [MCP] players",
		"Tracking 5 CAKE_SOUL items",
		"Tracking 5 DUECES_BUILDER_CLAY items",
		"Tracking 5 POTATO_BASKET items",
		"Tracking 5 ANCIENT_ELEVATOR items",
		"Tracking 5 WIZARD_PORTAL_MEMENTO items",
		"Tracking 5 RACING_HELMET items",
		"Tracking 5 DCTR_SPACE_HELM items",
		"In 1234 servers",
	}
	if !slices.Equal(presence.statuses, want) {
		t.Fatalf("statuses =\n%q\nwant\n%q", presence.statuses, want)
	}
}

// test_status_update_skips_when_gateway_transport_is_closing
func TestStatusUpdateSkipsWhenTheGatewayClosesDuringTheUpdate(t *testing.T) {
	var logs bytes.Buffer
	presence := &fakePresence{err: fmt.Errorf("Cannot write to closing transport: %w", ErrGatewayClosed)}
	tracker := newTracker(t, presence, &fakeRanks{}, &fakeItems{}, slog.New(slog.NewTextHandler(&logs, nil)))
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(presence.statuses) != 1 || tracker.index != 1 {
		t.Fatalf("statuses = %q, index = %d", presence.statuses, tracker.index)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "reconnecting") {
		t.Fatalf("logs = %s", logs.String())
	}
}

// test_status_update_skips_when_gateway_socket_is_closed
func TestStatusUpdateSkipsWhenTheGatewayIsClosed(t *testing.T) {
	var logs bytes.Buffer
	presence := &fakePresence{closed: true}
	tracker := newTracker(t, presence, &fakeRanks{}, &fakeItems{}, slog.New(slog.NewTextHandler(&logs, nil)))
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(presence.statuses) != 0 || tracker.index != 1 {
		t.Fatalf("statuses = %q, index = %d", presence.statuses, tracker.index)
	}
	if !strings.Contains(logs.String(), "Skipping status update while the Discord gateway is reconnecting.") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestOtherPresenceErrorsAreReturned(t *testing.T) {
	failure := errors.New("rate limited")
	tracker := newTracker(t, &fakePresence{err: failure}, &fakeRanks{}, &fakeItems{}, quiet)
	if _, err := tracker.Poll(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
}

// test_item_counts_are_reused_between_status_changes
func TestItemCountsAreReusedBetweenStatusChanges(t *testing.T) {
	presence := &fakePresence{}
	items := &fakeItems{count: 1234}
	tracker := newTracker(t, presence, &fakeRanks{}, items, quiet)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	tracker.now = func() time.Time { return now }
	for range 2 {
		if err := tracker.itemCountStatus(context.Background(), "TEST_MEMENTO"); err != nil {
			t.Fatal(err)
		}
	}
	if len(items.filters) != 1 || last(presence) != "Tracking 1,234 Test Memento items" {
		t.Fatalf("count calls = %d, status = %q", len(items.filters), last(presence))
	}
	if want := (bson.D{{Key: "itemId", Value: "TEST_MEMENTO"}}); !reflect.DeepEqual(items.filters[0], want) {
		t.Fatalf("filter = %#v", items.filters[0])
	}
	now = now.Add(CountTTL)
	if err := tracker.itemCountStatus(context.Background(), "TEST_MEMENTO"); err != nil {
		t.Fatal(err)
	}
	if len(items.filters) != 2 {
		t.Fatal("an expired count was reused")
	}
}

// test_poll_intervals_match_the_existing_bot (StatusUpdaterCog)
func TestNameAndInterval(t *testing.T) {
	tracker := newTracker(t, &fakePresence{}, &fakeRanks{}, &fakeItems{}, quiet)
	if tracker.Name() != "StatusUpdaterCog" || tracker.Interval() != 20*time.Second {
		t.Fatalf("%s %s", tracker.Name(), tracker.Interval())
	}
}
