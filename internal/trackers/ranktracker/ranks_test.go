package ranktracker

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/mojang"
)

// Ports of tests/test_trackers.py RankCacheTests and the rank parts of
// PollingTests and tests/test_contract.py.

const staffList = `{"staff": [{"id": "abc", "name": "Player"}]}`

func TestFormatRank(t *testing.T) {
	cases := map[string]string{
		"pig_plus_plus_plus": "[PIG+++]",
		"staff":              "[ዞ]",
		"STAFF":              "[ዞ]",
		"youtube":            "[YOUTUBE]",
		"game_master":        "[GAME MASTER]",
	}
	for rank, want := range cases {
		if got := FormatRank(rank); got != want {
			t.Errorf("FormatRank(%q) = %q, want %q", rank, got, want)
		}
	}
}

func TestRanknameKeepsThePlayerLists(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, `{"staff": []}`)
	e.api.json(ranknamePath+"Player", `{"rankname": "[ADMIN] Player"}`)
	if _, err := e.ranks.RankLists(context.Background()); err != nil {
		t.Fatal(err)
	}
	name, err := e.ranks.Rankname(context.Background(), "Player")
	if err != nil || name != "[ADMIN] Player" {
		t.Fatalf("Rankname = %q, %v", name, err)
	}
	if count, ok := e.ranks.CachedRankCount("staff"); !ok || count != 0 {
		t.Fatalf("cache dropped: %d %v", count, ok)
	}
}

func TestConcurrentRanknameLookupsShareOneRequest(t *testing.T) {
	e := newEnv(t, envOptions{})
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	answer := func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`{"rankname": "[MVP+] Player"}`))
	}
	// The first caller's spelling goes into the URL.
	e.api.handle(ranknamePath+strings.Repeat("a", 32), answer)
	e.api.handle(ranknamePath+strings.Repeat("A", 32), answer)
	var wg sync.WaitGroup
	names := make([]string, 2)
	errs := make([]error, 2)
	for i, identifier := range []string{strings.Repeat("a", 32), strings.Repeat("A", 32)} {
		wg.Go(func() { names[i], errs[i] = e.ranks.Rankname(context.Background(), identifier) })
	}
	<-started
	// Give the second caller time to join the running lookup.
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil || names[i] != "[MVP+] Player" {
			t.Fatalf("lookup %d = %q, %v", i, names[i], errs[i])
		}
	}
	if hits := e.api.count(ranknamePath+strings.Repeat("a", 32)) + e.api.count(ranknamePath+strings.Repeat("A", 32)); hits != 1 {
		t.Fatalf("%d requests", hits)
	}
}

func TestInvalidRanknameLookupNeverReachesTheAPI(t *testing.T) {
	e := newEnv(t, envOptions{})
	_, err := e.ranks.Rankname(context.Background(), "../ranks")
	if !mojang.IsNotFound(err) {
		t.Fatalf("error %v", err)
	}
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	if len(e.api.hits) != 0 {
		t.Fatalf("requests %v", e.api.hits)
	}
}

func TestRanknameAnswers(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.status(ranknamePath+"Missing", http.StatusNotFound)
	e.api.status(ranknamePath+"Gone", http.StatusGone)
	e.api.json(ranknamePath+"List", `["[VIP] List"]`)
	e.api.json(ranknamePath+"NoKey", `{"name": "x"}`)
	e.api.json(ranknamePath+"Number", `{"rankname": 5}`)
	e.api.json(ranknamePath+"Null", `{"rankname": null}`)
	e.api.json(ranknamePath+"Broken", `{"rankname": `)
	ctx := context.Background()
	if _, err := e.ranks.Rankname(ctx, "Missing"); !mojang.IsNotFound(err) {
		t.Errorf("404: %v", err)
	}
	if _, err := e.ranks.Rankname(ctx, "Gone"); err == nil || mojang.IsNotFound(err) {
		t.Errorf("410: %v", err)
	}
	for _, name := range []string{"List", "NoKey", "Number", "Null"} {
		if _, err := e.ranks.Rankname(ctx, name); !errors.Is(err, ErrBadRankname) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := e.ranks.Rankname(ctx, "Broken"); err == nil || errors.Is(err, ErrBadRankname) {
		t.Errorf("broken JSON: %v", err)
	}
}

func TestInvalidationDuringAFetchExpiresTheFetchedLists(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.handle(listsPath, func(w http.ResponseWriter, _ *http.Request) {
		e.ranks.Invalidate()
		_, _ = w.Write([]byte(staffList))
	})
	ctx := context.Background()
	lists, err := e.ranks.RankLists(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string][]Player{"staff": {{ID: "abc", Name: "Player"}}}; !reflect.DeepEqual(plain(lists), want) {
		t.Fatalf("lists %v", plain(lists))
	}
	if _, err := e.ranks.RankLists(ctx); err != nil {
		t.Fatal(err)
	}
	if hits := e.api.count(listsPath); hits != 2 {
		t.Fatalf("%d fetches", hits)
	}
}

func TestEmptyRankResponseDoesNotReplaceTheCache(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, staffList)
	ctx := context.Background()
	if _, err := e.ranks.RankLists(ctx); err != nil {
		t.Fatal(err)
	}
	cached := e.ranks.cache
	e.clock.Add(86401 * time.Second)
	e.api.json(listsPath, `{}`)
	if _, err := e.ranks.RankLists(ctx); !errors.Is(err, ErrBadLists) {
		t.Fatalf("error %v", err)
	}
	if e.ranks.cache != cached {
		t.Fatal("the cache changed")
	}
}

func TestMalformedRankListsAreRejected(t *testing.T) {
	bodies := []string{
		`[]`,
		`null`,
		`{"staff": null}`,
		`{"staff": [null]}`,
		`{"staff": [{"id": "a"}]}`,
		`{"staff": [{"id": "a", "name": null}]}`,
		`{"staff": [{"id": 1, "name": "x"}]}`,
		`{"staff": "a"}`,
	}
	for _, body := range bodies {
		e := newEnv(t, envOptions{})
		e.api.json(listsPath, body)
		if _, err := e.ranks.RankLists(context.Background()); !errors.Is(err, ErrBadLists) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// The lists decode like Python's json.loads: invalid JSON is an error of its
// own, and a repeated rank keeps its first position and its last list.
func TestRankListsDecodeLikePython(t *testing.T) {
	for _, body := range []string{`{"staff": []} {}`, `{"staff": []`, `{"staff": [}`, ``} {
		e := newEnv(t, envOptions{})
		e.api.json(listsPath, body)
		_, err := e.ranks.RankLists(context.Background())
		if err == nil || errors.Is(err, ErrBadLists) {
			t.Errorf("%q: %v, want a JSON error", body, err)
		}
	}
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, `{"staff": [{"id": "a", "name": "A"}], "youtube": [], "staff": [{"id": "b", "name": "B"}]}`)
	lists, err := e.ranks.RankLists(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := lists.Keys(); !slices.Equal(got, []string{"staff", "youtube"}) {
		t.Fatalf("ranks %v", got)
	}
	if staff, _ := lists.Get("staff"); !reflect.DeepEqual(staff, []Player{{ID: "b", Name: "B"}}) {
		t.Fatalf("staff %v", staff)
	}
}

func TestConcurrentReadsFetchOnceAndDoNotMutateTheCache(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, staffList)
	snapshots := make([]*Lists, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			lists, err := e.ranks.RankLists(context.Background())
			if err != nil {
				t.Error(err)
			}
			snapshots[i] = lists
		})
	}
	wg.Wait()
	players, _ := snapshots[0].Get("staff")
	players[0].Name = "Changed"
	cached, _ := e.ranks.cache.Get("staff")
	if cached[0].Name != "Player" {
		t.Fatalf("cache changed to %q", cached[0].Name)
	}
	other, _ := snapshots[1].Get("staff")
	if other[0].Name != "Player" {
		t.Fatalf("other snapshot changed to %q", other[0].Name)
	}
	if e.ranks.cache.Has("special") {
		t.Fatal("the cache has a special list")
	}
	if hits := e.api.count(listsPath); hits != 1 {
		t.Fatalf("%d fetches", hits)
	}
}

func TestRankCacheExpiresAfterItsTTL(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, staffList)
	ctx := context.Background()
	if _, err := e.ranks.RankLists(ctx); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(ListCacheTTL - time.Second)
	e.api.json(listsPath, `{"staff": []}`)
	lists, err := e.ranks.RankLists(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if players, _ := lists.Get("staff"); len(players) != 1 || e.api.count(listsPath) != 1 {
		t.Fatalf("refetched before the TTL: %v", plain(lists))
	}
	e.clock.Add(time.Second)
	lists, err = e.ranks.RankLists(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if players, _ := lists.Get("staff"); len(players) != 0 || e.api.count(listsPath) != 2 {
		t.Fatalf("did not refetch at the TTL: %v", plain(lists))
	}
}

func TestRankListsReplaceThePlayersOfInterest(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.ranks.AddPOI("old")
	e.api.json(listsPath, `{"staff": [{"id": "a", "name": "A"}], "youtube": [{"id": "b", "name": "B"}]}`)
	if _, err := e.ranks.RankLists(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := e.ranks.POIUUIDs()
	slices.Sort(got)
	if !slices.Equal(got, []string{"a", "b"}) || !e.ranks.IsPOI("a") || e.ranks.IsPOI("old") {
		t.Fatalf("POI %v", got)
	}
}

func TestRankListReadsOneRank(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath+"/youtube", `[{"id": "a", "name": "A"}, {"id": "b", "name": "B"}]`)
	e.api.json(listsPath+"/staff", `{"id": "a"}`)
	e.api.json(listsPath+"/mcp", `[{"id": "a"}]`)
	ctx := context.Background()
	players, err := e.ranks.RankList(ctx, "youtube")
	if err != nil || !reflect.DeepEqual(players, []Player{{"a", "A"}, {"b", "B"}}) {
		t.Fatalf("RankList = %v, %v", players, err)
	}
	for _, rank := range []string{"staff", "mcp"} {
		if _, err := e.ranks.RankList(ctx, rank); !errors.Is(err, ErrBadList) {
			t.Errorf("%s: %v", rank, err)
		}
	}
}

func TestRawRankListsKeepOrderAndReplaceThePlayersOfInterest(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(rawPath, `{"youtube": ["b", "a"], "staff": ["c"]}`)
	lists, err := e.ranks.RawRankLists(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if keys := lists.Keys(); !slices.Equal(keys, []string{"youtube", "staff"}) {
		t.Fatalf("keys %v", keys)
	}
	if uuids, _ := lists.Get("youtube"); !slices.Equal(uuids, []string{"b", "a"}) {
		t.Fatalf("youtube %v", uuids)
	}
	got := e.ranks.POIUUIDs()
	slices.Sort(got)
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("POI %v", got)
	}
	for _, body := range []string{`{}`, `[]`, `{"staff": null}`, `{"staff": [1]}`, `{"staff": [null]}`} {
		e.api.json(rawPath, body)
		if _, err := e.ranks.RawRankLists(context.Background()); !errors.Is(err, ErrBadRawLists) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestPlayerRanksKeepTheAPIOrder(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(listsPath, `{"youtube": [{"id": "b", "name": "B"}, {"id": "a", "name": "A"}],
		"staff": [{"id": "c", "name": "C"}, {"id": "b", "name": "B2"}]}`)
	ranks, err := e.ranks.PlayerRanks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if keys := ranks.Keys(); !slices.Equal(keys, []string{"b", "a", "c"}) {
		t.Fatalf("keys %v", keys)
	}
	// A player in two lists keeps the first place and the last rank.
	if b, _ := ranks.Get("b"); b != (PlayerRank{Rank: "staff", Name: "B2"}) {
		t.Fatalf("b %+v", b)
	}
}

// The status tracker's rank count cases from PollingTests.
func TestCachedRankCount(t *testing.T) {
	e := newEnv(t, envOptions{})
	if _, ok := e.ranks.CachedRankCount("staff"); ok {
		t.Fatal("a count without cached lists")
	}
	e.api.json(listsPath, `{"staff": [{"id": "one", "name": "One"}, {"id": "two", "name": "Two"}]}`)
	if _, err := e.ranks.RankLists(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count, ok := e.ranks.CachedRankCount("staff"); !ok || count != 2 {
		t.Fatalf("staff %d %v", count, ok)
	}
	// An empty or missing special rank counts 0.
	if count, ok := e.ranks.CachedRankCount("youtube"); !ok || count != 0 {
		t.Fatalf("youtube %d %v", count, ok)
	}
	// Lists older than the tracker TTL still serve the status.
	e.clock.Add(ListCacheTTL + 60*time.Second)
	if e.ranks.fresh(ListCacheTTL) != nil {
		t.Fatal("the lists are fresh for the tracker")
	}
	if count, ok := e.ranks.CachedRankCount("staff"); !ok || count != 2 {
		t.Fatalf("staff after the TTL %d %v", count, ok)
	}
	e.clock.Add(StatusMaxAge)
	if _, ok := e.ranks.CachedRankCount("staff"); ok {
		t.Fatal("a count from lists older than StatusMaxAge")
	}
	// Invalidated lists give no count.
	e.clock.Add(-StatusMaxAge)
	e.ranks.Invalidate()
	if _, ok := e.ranks.CachedRankCount("staff"); ok {
		t.Fatal("a count after Invalidate")
	}
}

func TestRankCountsRejectAMalformedResponse(t *testing.T) {
	e := newEnv(t, envOptions{})
	for _, body := range []string{`[]`, `{"staff": "3"}`, `{"staff": 3.0}`, `{"staff": null}`} {
		e.api.json(countsPath, body)
		if _, err := e.ranks.RankCounts(context.Background()); !errors.Is(err, ErrBadCounts) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestRankCountsSortLargestFirst(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.json(countsPath, `{"youtube": 3, "normal": 100, "staff": 5, "mcp": 3, "innit": true, "events": 0}`)
	list, err := e.ranks.RankCountList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []RankCount{{"normal", 100}, {"staff", 5}, {"youtube", 3}, {"mcp", 3}, {"innit", 1}, {"events", 0}}
	if !slices.Equal(list, want) {
		t.Fatalf("list %v", list)
	}
	counts, err := e.ranks.RankCounts(context.Background())
	if err != nil || counts["staff"] != 5 || len(counts) != 6 {
		t.Fatalf("counts %v %v", counts, err)
	}
	if got := countsRepr(list[:2]); got != "{'normal': 100, 'staff': 5}" {
		t.Fatalf("repr %s", got)
	}
}

func TestRankListsReturnA429AtOnce(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.api.status(listsPath, http.StatusTooManyRequests)
	start := time.Now()
	_, err := e.ranks.RankLists(context.Background())
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("error %v", err)
	}
	if e.api.count(listsPath) != 1 || time.Since(start) > time.Second {
		t.Fatalf("retried: %d requests in %s", e.api.count(listsPath), time.Since(start))
	}
}

func TestRankListsStopWhenTheContextEnds(t *testing.T) {
	e := newEnv(t, envOptions{})
	e.ranks.fetchSlot <- struct{}{}
	defer func() { <-e.ranks.fetchSlot }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := e.ranks.RankLists(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v", err)
	}
}
