package ranktracker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// Ports of the rank tracker cases in tests/test_trackers.py and
// tests/test_tracker_validation.py.

var rateLimit = &httpx.StatusError{Method: "GET", URL: "http://api/hypixel/rank/x", Status: 429}

func setWatchList(e *env, entries ...any) {
	data := store.NewMap[WatchEntry](len(entries) / 2)
	for i := 0; i < len(entries); i += 2 {
		data.Set(entries[i].(string), entries[i+1].(WatchEntry))
	}
	e.tracker.watchList.ResetLocal(data)
}

func legacy(rankname string) WatchEntry { return WatchEntry{Legacy: true, RankName: &rankname} }

func TestPollerContract(t *testing.T) {
	e := newEnv(t, envOptions{})
	if e.tracker.Name() != "RankTrackerCog" || e.tracker.Interval().Seconds() != 240 {
		t.Fatalf("%s %s", e.tracker.Name(), e.tracker.Interval())
	}
}

func TestNewWatchesTheSavedPlayers(t *testing.T) {
	e := newEnv(t, envOptions{})
	if !slices.Contains(e.logs.Messages(slog.LevelWarn), "The saved rank lists are empty.") {
		t.Fatalf("logs %v", e.logs.Messages(slog.LevelDebug))
	}
	if err := e.tracker.data.Replace(context.Background(), ranksOf([3]string{"u1", "A", "staff"}), nil); err != nil {
		t.Fatal(err)
	}
	ranks := NewRanks(httpx.New(e.server.URL, quiet), quiet)
	if _, err := New(context.Background(), Deps{DB: e.db, Ranks: ranks, Players: e.players, Subscriptions: defaultSubs()}); err != nil {
		t.Fatal(err)
	}
	if !ranks.IsPOI("u1") {
		t.Fatal("the saved player is not a player of interest")
	}
	if _, err := New(context.Background(), Deps{DB: e.db}); err == nil {
		t.Fatal("New accepted missing dependencies")
	}
}

func TestUnchangedWatchlistKeepsThePlayerLists(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, `{"staff": []}`)
	if _, err := e.ranks.RankLists(context.Background()); err != nil {
		t.Fatal(err)
	}
	setWatchList(e, "a", legacy("same"))
	e.tracker.rankname = func(context.Context, string) (string, error) { return "same", nil }
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.ranks.CachedRankCount("staff"); !ok {
		t.Fatal("the scan dropped the cached lists")
	}
}

func TestRateLimitStopsTheWatchlistWithoutChangingPlayers(t *testing.T) {
	e := newEnv(t, envOptions{})
	setWatchList(e, "first", legacy("same"), "second", legacy("same"))
	var asked []string
	e.tracker.rankname = func(_ context.Context, uuid string) (string, error) {
		asked = append(asked, uuid)
		return "", rateLimit
	}
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"first"}) {
		t.Fatalf("asked %v", asked)
	}
	if got := plain(e.tracker.watchList.Data()); !reflect.DeepEqual(got, map[string]WatchEntry{"first": legacy("same"), "second": legacy("same")}) {
		t.Fatalf("watchlist %v", got)
	}
	if !slices.Contains(e.logs.Messages(slog.LevelWarn), "The rank API rate limit stopped the watchlist scan.") {
		t.Fatal("no warning")
	}
}

func TestUnknownWatchedPlayerLogsAWarningNotAnError(t *testing.T) {
	e := newEnv(t, envOptions{})
	entry := WatchEntry{Name: str("First")}
	setWatchList(e, "first", entry)
	e.logs.Reset()
	e.tracker.rankname = func(context.Context, string) (string, error) {
		return "", &mojang.NotFoundError{Identifier: "first"}
	}
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	lines := e.logs.Lines(slog.LevelWarn)
	if len(lines) != 1 || lines[0].Level != slog.LevelWarn ||
		lines[0].Message != "The rank API does not know watched player first." {
		t.Fatalf("logs %+v", lines)
	}
	if got, _ := e.tracker.watchList.Get("first"); !reflect.DeepEqual(got, entry) {
		t.Fatalf("entry %+v", got)
	}
}

// In Python a null rankname is a ValueError: the scan logs it and keeps the
// entry as it was. One null answer must not drop a watched player. Found in
// the phase 3 review.
func TestNullRanknameKeepsTheWatchedPlayer(t *testing.T) {
	e := newEnv(t, envOptions{})
	uuid := "0123456789abcdef0123456789abcdef"
	entry := WatchEntry{Name: str("A"), AddedBy: id(1)}.WithRankName("§b[MVP+] A")
	setWatchList(e, uuid, entry)
	e.api.json(ranknamePath+uuid, `{"rankname": null}`)
	e.logs.Reset()
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, ok := e.tracker.watchList.Get(uuid); !ok || !reflect.DeepEqual(got, entry) {
		t.Fatalf("entry %+v, %v; want it unchanged", got, ok)
	}
	if want := "Cannot update player " + uuid + " in the rank watchlist."; !slices.Contains(e.logs.Messages(slog.LevelError), want) {
		t.Fatalf("errors %v; want %q", e.logs.Messages(slog.LevelError), want)
	}
}

func TestOtherWatchlistErrorsAreLoggedAndTheScanGoesOn(t *testing.T) {
	e := newEnv(t, envOptions{})
	setWatchList(e, "first", legacy("old"), "second", legacy("old"))
	e.tracker.rankname = func(_ context.Context, uuid string) (string, error) {
		if uuid == "first" {
			return "", errors.New("connection reset")
		}
		return "new", nil
	}
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(e.logs.Messages(slog.LevelError), "Cannot update player first in the rank watchlist.") {
		t.Fatalf("logs %v", e.logs.Messages(slog.LevelError))
	}
	if keys := e.tracker.watchList.Data().Keys(); !slices.Equal(keys, []string{"first"}) {
		t.Fatalf("keys %v", keys)
	}
}

func TestWatchlistStopsWhenTheContextEnds(t *testing.T) {
	e := newEnv(t, envOptions{})
	setWatchList(e, "first", legacy("old"), "second", legacy("old"))
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	e.tracker.rankname = func(ctx context.Context, _ string) (string, error) {
		calls++
		cancel()
		return "", ctx.Err()
	}
	if err := e.tracker.doWatchlist(ctx); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("error %v after %d calls", err, calls)
	}
}

func TestWatchlistCanRemoveMoreThanOnePlayer(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, `{"staff": []}`)
	if _, err := e.ranks.RankLists(context.Background()); err != nil {
		t.Fatal(err)
	}
	setWatchList(e, "a", legacy("old"), "b", legacy("old"))
	var saves atomic.Int32
	e.db.SetWriteHook(func(point store.WritePoint, tracker string) error {
		if point == store.PointSave && tracker == WatchListName {
			saves.Add(1)
		}
		return nil
	})
	e.tracker.rankname = func(context.Context, string) (string, error) { return "new", nil }
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.tracker.watchList.Len() != 0 || saves.Load() != 2 {
		t.Fatalf("%d left after %d saves", e.tracker.watchList.Len(), saves.Load())
	}
	// A changed rank makes the next read fetch the lists again.
	if _, ok := e.ranks.CachedRankCount("staff"); ok {
		t.Fatal("the lists were not invalidated")
	}
}

func TestWatchlistScanKeepsAnEntryChangedDuringLookup(t *testing.T) {
	e := newEnv(t, envOptions{})
	old := WatchEntry{Name: str("A"), AddedBy: id(1)}
	replacement := WatchEntry{Name: str("A"), AddedBy: id(2)}
	setWatchList(e, "a", old)
	e.tracker.rankname = func(context.Context, string) (string, error) {
		// An unwatch and a new watch land while the rank is fetched.
		setWatchList(e, "a", replacement)
		return "rank", nil
	}
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := plain(e.tracker.watchList.Data()); !reflect.DeepEqual(got, map[string]WatchEntry{"a": replacement}) {
		t.Fatalf("watchlist %v", got)
	}
}

func TestUnwatchDuringARankLookupIsKept(t *testing.T) {
	e := newEnv(t, envOptions{})
	setWatchList(e, "a", WatchEntry{Name: str("A"), AddedBy: id(1)})
	e.tracker.rankname = func(ctx context.Context, _ string) (string, error) {
		// /ranks unwatch runs while the rank lookup waits on the network.
		if _, err := e.tracker.watchList.RemoveAndSave(ctx, "a", store.AnyValue[WatchEntry]()); err != nil {
			t.Error(err)
		}
		return "[VIP] A", nil
	}
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.tracker.watchList.Len() != 0 {
		t.Fatalf("watchlist %v", plain(e.tracker.watchList.Data()))
	}
}

func TestFirstScanKeepsWhoAddedThePlayer(t *testing.T) {
	e := newEnv(t, envOptions{})
	setWatchList(e, "b", NewWatchEntry("Player", 1))
	e.tracker.rankname = func(context.Context, string) (string, error) { return "§7Player", nil }
	if err := e.tracker.doWatchlist(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := WatchEntry{RankName: str("§7Player"), Name: str("Player"), AddedBy: id(1)}
	if got, _ := e.tracker.watchList.Get("b"); !reflect.DeepEqual(got, want) {
		t.Fatalf("entry %+v", got)
	}
	raw, ok, err := e.db.LoadState(context.Background(), WatchListName)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	var saved map[string]map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved, map[string]map[string]any{"b": {"rankname": "§7Player", "name": "Player", "added_by": 1.0}}) {
		t.Fatalf("saved %s", raw)
	}
}

func TestRankPollFallsBackToRawUUIDsOn429(t *testing.T) {
	channels := newFakeChannels(textChannel(2, "staff-5"))
	e := newEnv(t, envOptions{channels: channels})
	e.tracker.data.ResetLocal(ranksOf([3]string{"u1", "Alice", "youtube"}, [3]string{"u2", "Bob", "staff"}))
	e.api.status(listsPath, http.StatusTooManyRequests)
	e.api.json(rawPath, `{"staff": ["u1", "u3", "u4"]}`)
	e.players.players = map[string]*mojang.Player{"u3": {ID: "u3", Name: "Charlie"}}
	e.ranks.setPOI(map[string]struct{}{})
	if _, err := e.tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	poi := e.ranks.POIUUIDs()
	slices.Sort(poi)
	if !slices.Equal(poi, []string{"u1", "u3", "u4"}) {
		t.Fatalf("POI %v", poi)
	}
	if e.api.count(rawPath) != 1 {
		t.Fatalf("%d raw fetches", e.api.count(rawPath))
	}
	if !reflect.DeepEqual(e.players.calls, [][]string{{"u3", "u4"}}) {
		t.Fatalf("bulk calls %v", e.players.calls)
	}
	var titles []string
	for _, alert := range queued(t, e.db) {
		titles = append(titles, alert.Title)
	}
	want := []string{
		"Alice went from [YOUTUBE] to [ዞ] rank!", // channel 1
		"Alice went from [YOUTUBE] to [ዞ] rank!", // channel 2
		"Charlie now has [ዞ] rank!",
		"Bob has lost [ዞ] rank",
	}
	if !slices.Equal(titles, want) {
		t.Fatalf("alerts %q", titles)
	}
	if renames := channels.renamed(); !reflect.DeepEqual(renames, []rename{{2, "staff-2"}}) {
		t.Fatalf("renames %v", renames)
	}
	wantState := map[string]PlayerRank{"u1": {"staff", "Alice"}, "u3": {"staff", "Charlie"}}
	if got := plain(e.tracker.data.Data()); !reflect.DeepEqual(got, wantState) {
		t.Fatalf("state %v", got)
	}
	if !slices.Contains(e.logs.Messages(slog.LevelWarn),
		"The rank list API returned 429. Used raw rank UUIDs; name changes are paused until it recovers (1 new player lookups deferred).") {
		t.Fatalf("logs %v", e.logs.Messages(slog.LevelWarn))
	}
}

func TestRawRankFallbackDefersNewPlayersWhenBulkFails(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.tracker.data.ResetLocal(ranksOf([3]string{"u1", "Alice", "youtube"}))
	e.api.json(rawPath, `{"staff": ["u1", "u3"]}`)
	e.players.err = rateLimit
	ranks, err := e.tracker.rawPlayerRanks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := plain(ranks); !reflect.DeepEqual(got, map[string]PlayerRank{"u1": {"staff", "Alice"}}) {
		t.Fatalf("ranks %v", got)
	}
	warnings := e.logs.Messages(slog.LevelWarn)
	if !slices.Contains(warnings, "Cannot resolve 1 new ranked players during the raw rank fallback.") ||
		!slices.Contains(warnings, "The rank list API returned 429. Used raw rank UUIDs; name changes are paused until it recovers (1 new player lookups deferred).") {
		t.Fatalf("logs %v", warnings)
	}
}

func TestRawRankFallbackWithoutNewPlayersSkipsTheLookup(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.tracker.data.ResetLocal(ranksOf([3]string{"u1", "Alice", "youtube"}))
	e.api.json(rawPath, `{"staff": ["u1"]}`)
	if _, err := e.tracker.rawPlayerRanks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.players.calls) != 0 {
		t.Fatalf("bulk calls %v", e.players.calls)
	}
	if !slices.Contains(e.logs.Messages(slog.LevelWarn),
		"The rank list API returned 429. Used raw rank UUIDs; name changes are paused until it recovers.") {
		t.Fatalf("logs %v", e.logs.Messages(slog.LevelWarn))
	}
}

func TestRankPollReturnsThe429WhenLocalRanksAreEmpty(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.status(listsPath, http.StatusTooManyRequests)
	if _, err := e.tracker.Poll(context.Background()); !httpx.IsStatus(err, 429) {
		t.Fatalf("error %v", err)
	}
	if e.api.count(rawPath) != 0 {
		t.Fatal("asked for the raw lists without saved ranks")
	}
}

func TestRankPollReturnsOtherHTTPErrors(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.tracker.data.ResetLocal(ranksOf([3]string{"u1", "Alice", "youtube"}))
	serverError := &httpx.StatusError{Method: "GET", URL: "http://api/hypixel/ranks", Status: 502}
	e.tracker.playerRanks = func(context.Context) (*store.Map[PlayerRank], error) { return nil, serverError }
	if _, err := e.tracker.Poll(context.Background()); !httpx.IsStatus(err, 502) {
		t.Fatalf("error %v", err)
	}
}

func TestFirstPollSavesWithoutAlerts(t *testing.T) {
	channels := newFakeChannels(textChannel(1, "youtube-0"))
	e := newEnv(t, envOptions{channels: channels})
	e.api.json(listsPath, `{"youtube": [{"id": "a", "name": "A"}]}`)
	if _, err := e.tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if alerts := queued(t, e.db); len(alerts) != 0 {
		t.Fatalf("alerts %v", alerts)
	}
	if got := plain(e.tracker.data.Data()); !reflect.DeepEqual(got, map[string]PlayerRank{"a": {"youtube", "A"}}) {
		t.Fatalf("state %v", got)
	}
	if !reflect.DeepEqual(channels.renamed(), []rename{{1, "youtube-1"}}) {
		t.Fatalf("renames %v", channels.renamed())
	}
	if !slices.Contains(e.logs.Messages(slog.LevelInfo), "Saved the first rank lists without alerts.") {
		t.Fatal("no log")
	}
}

func TestFailedRankSaveQueuesEachAlertOnceOnRetry(t *testing.T) {
	subs := rankSubs(
		section("youtube", channel(1, "yt")),
		section("staff", channel(2, "staff")),
		section("special", channel(3, "s")),
	)
	e := newEnv(t, envOptions{subs: subs})
	before := ranksOf([3]string{"player", "Before", "youtube"})
	after := ranksOf([3]string{"player", "After", "staff"})
	e.tracker.data.ResetLocal(before.Clone())
	e.tracker.playerRanks = staticRanks(after)
	var failures atomic.Int32
	failures.Store(1)
	e.db.SetWriteHook(func(point store.WritePoint, tracker string) error {
		if point == store.PointSave && tracker == StateName && failures.Add(-1) >= 0 {
			return errors.New("disk full")
		}
		return nil
	})
	if _, err := e.tracker.Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("error %v", err)
	}
	if !reflect.DeepEqual(plain(e.tracker.data.Data()), plain(before)) || len(queued(t, e.db)) != 0 {
		t.Fatal("the failed save changed the state or queued alerts")
	}
	for range 2 {
		if _, err := e.tracker.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(plain(e.tracker.data.Data()), plain(after)) {
		t.Fatalf("state %v", plain(e.tracker.data.Data()))
	}
	want := []queuedAlert{
		{1, "yt", "After went from [YOUTUBE] to [ዞ] rank!"},
		{2, "staff", "After went from [YOUTUBE] to [ዞ] rank!"},
		{2, "", "Before changed their IGN to After"},
	}
	if got := queued(t, e.db); !reflect.DeepEqual(got, want) {
		t.Fatalf("alerts %+v", got)
	}
}

func TestUnchangedRankListsDoNotRewriteTheState(t *testing.T) {
	channels := newFakeChannels(textChannel(1, "youtube-5"))
	e := newEnv(t, envOptions{channels: channels})
	ranks := ranksOf([3]string{"player", "Name", "youtube"})
	e.tracker.data.ResetLocal(ranks.Clone())
	e.tracker.playerRanks = staticRanks(ranks)
	var saves atomic.Int32
	e.db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointSave {
			saves.Add(1)
		}
		return nil
	})
	if _, err := e.tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if saves.Load() != 0 {
		t.Fatalf("%d saves", saves.Load())
	}
	if !reflect.DeepEqual(channels.renamed(), []rename{{1, "youtube-1"}}) {
		t.Fatalf("renames %v", channels.renamed())
	}
}

func TestOnlyOrderChangesDoNotRewriteTheState(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.tracker.data.ResetLocal(ranksOf([3]string{"a", "A", "youtube"}, [3]string{"b", "B", "staff"}))
	e.tracker.playerRanks = staticRanks(ranksOf([3]string{"b", "B", "staff"}, [3]string{"a", "A", "youtube"}))
	var saves atomic.Int32
	e.db.SetWriteHook(func(store.WritePoint, string) error { saves.Add(1); return nil })
	if _, err := e.tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if saves.Load() != 0 || len(queued(t, e.db)) != 0 {
		t.Fatalf("%d saves", saves.Load())
	}
}

func TestRankListThatShrinksByHalfNeedsConfirmation(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.tracker.data.ResetLocal(sixYouTubers())
	e.api.json(listsPath, `{"youtube": [{"id": "0", "name": "P0"}]}`)
	ctx := context.Background()
	for range 2 {
		if _, err := e.tracker.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if alerts := queued(t, e.db); len(alerts) != 0 {
		t.Fatalf("alerts before confirmation %v", alerts)
	}
	// Each unconfirmed poll invalidates the lists, so every poll fetches.
	if e.api.count(listsPath) != 2 {
		t.Fatalf("%d fetches", e.api.count(listsPath))
	}
	errorsLogged := e.logs.Messages(slog.LevelError)
	if !slices.Equal(errorsLogged, []string{
		"Rank lists shrank by more than half for youtube. Check 1 of 3.",
		"Rank lists shrank by more than half for youtube. Check 2 of 3.",
	}) {
		t.Fatalf("logs %v", errorsLogged)
	}
	if _, err := e.tracker.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, alert := range queued(t, e.db) {
		if strings.HasSuffix(alert.Title, " has lost [YOUTUBE] rank") {
			removed++
		}
	}
	if removed != 5 {
		t.Fatalf("%d removals", removed)
	}
	if got := plain(e.tracker.data.Data()); !reflect.DeepEqual(got, map[string]PlayerRank{"0": {"youtube", "P0"}}) {
		t.Fatalf("state %v", got)
	}
	if e.tracker.shrunkenPolls != 0 || e.tracker.hasShrunken {
		t.Fatalf("shrunken %d %v", e.tracker.shrunkenPolls, e.tracker.hasShrunken)
	}
}

func TestDifferentPartialListsResetConfirmationAndKeepChannelCounts(t *testing.T) {
	channels := newFakeChannels(textChannel(1, "youtube-6"))
	e := newEnv(t, envOptions{channels: channels})
	before := sixYouTubers()
	e.tracker.data.ResetLocal(before.Clone())
	var snapshots []*store.Map[PlayerRank]
	for i := range 3 {
		player, _ := before.Get(string(rune('0' + i)))
		snapshot := store.NewMap[PlayerRank](1)
		snapshot.Set(string(rune('0'+i)), player)
		snapshots = append(snapshots, snapshot)
	}
	e.tracker.playerRanks = staticRanks(snapshots...)
	ctx := context.Background()
	for range snapshots {
		e.ranks.setPOI(map[string]struct{}{})
		if _, err := e.tracker.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if e.tracker.shrunkenPolls != 1 {
			t.Fatalf("shrunken polls %d", e.tracker.shrunkenPolls)
		}
		for uuid := range before.All() {
			if !e.ranks.IsPOI(uuid) {
				t.Fatalf("%s is not a player of interest", uuid)
			}
		}
	}
	if !reflect.DeepEqual(plain(e.tracker.data.Data()), plain(before)) || len(queued(t, e.db)) != 0 {
		t.Fatal("an unconfirmed poll changed the state")
	}
	if channels.lookupCount() != 0 {
		t.Fatal("an unconfirmed poll updated the stat channels")
	}
	if _, err := e.tracker.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if channels.lookupCount() != 0 {
		t.Fatal("the second check updated the stat channels")
	}
	if _, err := e.tracker.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if removed := len(queued(t, e.db)); removed != 5 {
		t.Fatalf("%d removals", removed)
	}
	if got := plain(e.tracker.data.Data()); !reflect.DeepEqual(got, plain(snapshots[2])) {
		t.Fatalf("state %v", got)
	}
	if !reflect.DeepEqual(channels.renamed(), []rename{{1, "youtube-1"}}) {
		t.Fatalf("renames %v", channels.renamed())
	}
	if e.tracker.shrunkenPolls != 0 || e.tracker.hasShrunken || e.tracker.shrunkenChanges != nil {
		t.Fatal("the confirmation state was not reset")
	}
}

func TestHealthyResponseResetsPendingRankRemovals(t *testing.T) {
	e := newEnv(t, envOptions{})
	before := sixYouTubers()
	after := ranksOf([3]string{"0", "P0", "youtube"})
	e.tracker.data.ResetLocal(before.Clone())
	results := []*store.Map[PlayerRank]{after, before, after}
	index := 0
	e.tracker.playerRanks = func(context.Context) (*store.Map[PlayerRank], error) {
		result := results[index].Clone()
		index++
		return result, nil
	}
	ctx := context.Background()
	for range 2 {
		if _, err := e.tracker.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if e.tracker.shrunkenPolls != 0 || e.tracker.hasShrunken {
		t.Fatal("a healthy poll kept the pending removals")
	}
	if _, err := e.tracker.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, e.db)) != 0 || e.tracker.shrunkenPolls != 1 {
		t.Fatalf("alerts %v, shrunken polls %d", queued(t, e.db), e.tracker.shrunkenPolls)
	}
	if !reflect.DeepEqual(plain(e.tracker.data.Data()), plain(before)) {
		t.Fatal("the state changed")
	}
}

func TestSmallRankChangesDoNotNeedConfirmation(t *testing.T) {
	before := sixYouTubers()
	after := before.Clone()
	after.Delete("0")
	if got := ShrunkenRanks(before, after); len(got) != 0 {
		t.Fatalf("shrunken %v", got)
	}
	if got := ShrunkenRanks(ranksOf([3]string{"a", "A", "mojang"}), store.NewMap[PlayerRank](0)); len(got) != 0 {
		t.Fatalf("shrunken %v", got)
	}
}

func TestRankChangeSendsOneAlertToBothRanksChannels(t *testing.T) {
	subs := rankSubs(
		section("youtube", channel(1, "a"), channel(2, "b")),
		section("staff", channel(2, "c"), channel(3, "d")),
	)
	e := newEnv(t, envOptions{subs: subs})
	alerts := e.tracker.onRankChange("uuid", "Name", "youtube", "staff")
	var got []queuedAlert
	for _, alert := range alerts {
		got = append(got, queuedAlert{ChannelID: alert.ChannelID, Content: *alert.Content, Title: alert.Embeds[0].Title})
	}
	title := "Name went from [YOUTUBE] to [ዞ] rank!"
	want := []queuedAlert{{1, "a", title}, {2, "c", title}, {3, "d", title}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("alerts %+v", got)
	}
}

func TestChannelCountsDoNotAddASyntheticPlayerRank(t *testing.T) {
	subs := rankSubs(section("innit", channel(1, "")), section("special", channel(2, "")))
	e := newEnv(t, envOptions{subs: subs})
	counts := store.NewMap[int](1)
	counts.Set("innit", 1)
	// An uncached channel, such as an archived thread, is skipped quietly.
	if err := e.tracker.editStatChannels(context.Background(), counts); err != nil {
		t.Fatal(err)
	}
	if len(e.logs.Lines(slog.LevelError)) != 0 {
		t.Fatalf("logs %v", e.logs.Messages(slog.LevelError))
	}
	if keys := counts.Keys(); !slices.Equal(keys, []string{"innit"}) {
		t.Fatalf("counts changed: %v", keys)
	}
}

func TestStatChannelsAreRenamedToTheirCounts(t *testing.T) {
	thread := textChannel(5, "youtube-0")
	thread.Type = discordgo.ChannelTypeGuildPublicThread
	news := textChannel(6, "special-0")
	news.Type = discordgo.ChannelTypeGuildNews
	channels := newFakeChannels(
		textChannel(1, "youtube-0"),   // renamed
		textChannel(2, "youtube-2"),   // already right
		textChannel(3, "general"),     // not a stat channel
		textChannel(4, "special-1"),   // renamed with the special count
		thread,                        // threads are never stat channels
		news,                          // announcement channels are text channels
		textChannel(7, "staff-chat-"), // the prefix is only the rank and a dash
	)
	subs := rankSubs(
		section("youtube", channel(1, ""), channel(2, ""), channel(3, ""), channel(5, ""), channel(99, "")),
		section("staff", channel(7, "")),
		section("special", channel(4, ""), channel(6, "")),
	)
	e := newEnv(t, envOptions{subs: subs, channels: channels})
	ranks := ranksOf(
		[3]string{"a", "A", "youtube"}, [3]string{"b", "B", "youtube"},
		[3]string{"c", "C", "mcp"}, [3]string{"d", "D", "mojang"}, [3]string{"e", "E", "mcp"},
	)
	if err := e.tracker.updateStatChannels(context.Background(), ranks); err != nil {
		t.Fatal(err)
	}
	got := channels.renamed()
	slices.SortFunc(got, func(a, b rename) int { return int(a.channelID - b.channelID) })
	want := []rename{{1, "youtube-2"}, {4, "special-3"}, {6, "special-3"}, {7, "staff-0"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("renames %v", got)
	}
	if !slices.Contains(e.logs.Messages(slog.LevelInfo), "renaming #youtube-0 (1) to youtube-2") {
		t.Fatalf("logs %v", e.logs.Messages(slog.LevelInfo))
	}
}

func TestFailedRenamesAreLogged(t *testing.T) {
	channels := newFakeChannels(textChannel(1, "youtube-0"), textChannel(2, "youtube-0"))
	channels.err = errors.New("403 Forbidden")
	e := newEnv(t, envOptions{subs: rankSubs(section("youtube", channel(1, ""), channel(2, ""))), channels: channels})
	counts := store.NewMap[int](1)
	counts.Set("youtube", 3)
	if err := e.tracker.editStatChannels(context.Background(), counts); err != nil {
		t.Fatal(err)
	}
	if got := e.logs.Messages(slog.LevelError); !slices.Equal(got, []string{"Cannot rename a rank channel.", "Cannot rename a rank channel."}) {
		t.Fatalf("logs %v", got)
	}
}

func TestPanickingRenamesAreLoggedAsErrors(t *testing.T) {
	channels := newFakeChannels(textChannel(1, "youtube-0"), textChannel(2, "youtube-0"))
	channels.panics = "rename failed"
	e := newEnv(t, envOptions{subs: rankSubs(section("youtube", channel(1, ""), channel(2, ""))), channels: channels})
	counts := store.NewMap[int](1)
	counts.Set("youtube", 3)
	if err := e.tracker.editStatChannels(context.Background(), counts); err != nil {
		t.Fatal(err)
	}
	lines := e.logs.Lines(slog.LevelError)
	if len(lines) != 2 {
		t.Fatalf("logs %v", e.logs.Messages(slog.LevelError))
	}
	for _, line := range lines {
		var panicked *safego.PanicError
		if line.Message != "Cannot rename a rank channel." || !errors.As(line.Error, &panicked) || panicked.Value != "rename failed" {
			t.Errorf("line %q with error %v, want the rename panic", line.Message, line.Error)
		}
	}
}

// endedContext reports that it has ended but never closes Done, so a
// rename starts while ctx.Err() is already set.
type endedContext struct{ context.Context }

func (endedContext) Err() error { return context.Canceled }

// A panic is logged even after ctx ends, when a plain rename error would be
// taken for the cancellation and dropped.
func TestPanickingRenameIsLoggedAfterCancel(t *testing.T) {
	channels := newFakeChannels(textChannel(1, "youtube-0"))
	channels.panics = "rename failed"
	e := newEnv(t, envOptions{subs: rankSubs(section("youtube", channel(1, ""))), channels: channels})
	counts := store.NewMap[int](1)
	counts.Set("youtube", 3)
	if err := e.tracker.editStatChannels(endedContext{context.Background()}, counts); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	lines := e.logs.Lines(slog.LevelError)
	var panicked *safego.PanicError
	if len(lines) != 1 || !errors.As(lines[0].Error, &panicked) {
		t.Fatalf("logged %+v, want only the rename panic", lines)
	}
}

func TestRenamesRunAtOnceWithALimit(t *testing.T) {
	var cached []*discordgo.Channel
	sec := section("youtube")
	for i := range 20 {
		cached = append(cached, textChannel(int64(i+1), "youtube-0"))
		sec.Channels = append(sec.Channels, channel(int64(i+1), ""))
	}
	channels := newFakeChannels(cached...)
	channels.block = make(chan struct{})
	e := newEnv(t, envOptions{subs: rankSubs(sec), channels: channels})
	counts := store.NewMap[int](1)
	counts.Set("youtube", 1)
	done := make(chan error, 1)
	go func() { done <- e.tracker.editStatChannels(context.Background(), counts) }()
	waitUntil(t, func() bool {
		channels.mu.Lock()
		defer channels.mu.Unlock()
		return channels.inFlight == renameConcurrency
	})
	close(channels.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(channels.renamed()) != 20 || channels.maxInFlight != renameConcurrency {
		t.Fatalf("%d renames, at most %d at once", len(channels.renamed()), channels.maxInFlight)
	}
}

func TestSessionChannelsCopyTheCacheAndRename(t *testing.T) {
	var requests []string
	session, err := discordgo.New("Bot token")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.Method+" "+req.URL.Path)
		return jsonResponse(req, `{"id": "1", "name": "youtube-2"}`), nil
	})}
	if err := session.State.GuildAdd(&discordgo.Guild{ID: "9"}); err != nil {
		t.Fatal(err)
	}
	if err := session.State.ChannelAdd(&discordgo.Channel{ID: "1", GuildID: "9", Name: "youtube-1", Type: discordgo.ChannelTypeGuildText}); err != nil {
		t.Fatal(err)
	}
	channels := SessionChannels{Session: session}
	copied := channels.Channel(1)
	if copied == nil || copied.Name != "youtube-1" {
		t.Fatalf("channel %+v", copied)
	}
	copied.Name = "changed"
	if cached, _ := session.State.Channel("1"); cached.Name != "youtube-1" {
		t.Fatal("Channel returned the cached channel itself")
	}
	if channels.Channel(2) != nil || (SessionChannels{}).Channel(1) != nil {
		t.Fatal("found a channel that is not cached")
	}
	if err := channels.RenameChannel(context.Background(), 1, "youtube-2"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(requests, []string{"PATCH /api/v" + discordgo.APIVersion + "/channels/1"}) {
		t.Fatalf("requests %v", requests)
	}
}

func TestWatchEntryJSON(t *testing.T) {
	cases := []struct {
		json  string
		entry WatchEntry
		out   string
	}{
		{`"[MVP+] Player"`, legacy("[MVP+] Player"), `"[MVP+] Player"`},
		{`{"rankname": null, "name": "P", "added_by": 447861538095759365}`,
			WatchEntry{Name: str("P"), AddedBy: id(447861538095759365)},
			`{"rankname":null,"name":"P","added_by":447861538095759365}`},
		{`{"name": "P", "rankname": "§7P", "added_by": 1}`,
			WatchEntry{RankName: str("§7P"), Name: str("P"), AddedBy: id(1)},
			`{"rankname":"§7P","name":"P","added_by":1}`},
		{`{}`, WatchEntry{}, `{"rankname":null}`},
	}
	for _, tc := range cases {
		var entry WatchEntry
		if err := json.Unmarshal([]byte(tc.json), &entry); err != nil {
			t.Fatalf("%s: %v", tc.json, err)
		}
		if !reflect.DeepEqual(entry, tc.entry) {
			t.Fatalf("%s: %+v", tc.json, entry)
		}
		out, err := json.Marshal(entry)
		if err != nil || string(out) != tc.out {
			t.Fatalf("%s: %s %v", tc.json, out, err)
		}
	}
	for _, bad := range []string{`5`, `null`, `[]`, `{"rankname": 5}`} {
		var entry WatchEntry
		if err := json.Unmarshal([]byte(bad), &entry); err == nil {
			t.Errorf("%s decoded", bad)
		}
	}
	entry := NewWatchEntry("P", 7)
	if entry.NameOr("uuid") != "P" || (WatchEntry{}).NameOr("uuid") != "uuid" ||
		entry.AddedByText() != "7" || (WatchEntry{}).AddedByText() != "None" ||
		!entry.AddedByUser(7) || entry.AddedByUser(8) || legacy("x").AddedByUser(0) {
		t.Fatal("accessors")
	}
}
