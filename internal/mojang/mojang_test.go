package mojang

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/httpx"
)

var testUUID string = strings.Repeat("a", 32)

const playerBody string = `{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"Player"}`

// fakeAPI is a stand-in for the RagingEnby player API that records requests.
type fakeAPI struct {
	mu    sync.Mutex
	gets  []string
	posts [][]string
}

func (f *fakeAPI) getCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.gets)
}

func (f *fakeAPI) postBodies() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts)
}

// newTestClient starts a fake API and returns a client that talks to it.
// handler answers each request after it has been recorded.
func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		if r.Method == http.MethodPost {
			var keys []string
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &keys); err != nil {
				t.Errorf("bulk body %q is not a list of strings: %v", body, err)
			}
			api.posts = append(api.posts, keys)
		} else {
			api.gets = append(api.gets, r.URL.Path)
		}
		api.mu.Unlock()
		if handler == nil {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	httpClient := httpx.New(server.URL, slog.New(slog.DiscardHandler))
	t.Cleanup(httpClient.Close)
	return New(httpClient), api
}

func respond(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func TestCacheNormalizesNamesAndUUIDs(t *testing.T) {
	client, api := newTestClient(t, nil)
	player := client.NewPlayer("Player", testUUID, time.Time{})
	for _, identifier := range []string{"PLAYER", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"} {
		got, err := client.Get(t.Context(), identifier)
		if err != nil {
			t.Fatalf("Get(%q): %v", identifier, err)
		}
		if got != player {
			t.Errorf("Get(%q) returned another player", identifier)
		}
	}
	if api.getCount() != 0 {
		t.Errorf("the API was asked %d times, want 0", api.getCount())
	}
}

func TestCacheRemovesThePreviousNameAfterARename(t *testing.T) {
	client, _ := newTestClient(t, nil)
	client.NewPlayer("Before", testUUID, time.Time{})
	current := client.NewPlayer("After", testUUID, time.Time{})
	if got := client.Cached("Before"); got != nil {
		t.Errorf("Cached(Before) = %v, want nil", got)
	}
	if got := client.Cached("After"); got != current {
		t.Errorf("Cached(After) = %v, want the renamed player", got)
	}
	if got := client.Cached(testUUID); got != current {
		t.Errorf("Cached(uuid) = %v, want the renamed player", got)
	}
}

func TestCacheEvictsOldEntriesAtItsSizeLimit(t *testing.T) {
	client, _ := newTestClient(t, nil)
	client.maxEntries = 4
	for index := range 3 {
		client.NewPlayer(fmt.Sprintf("Player%d", index), fmt.Sprintf("%032x", index), time.Time{})
	}
	if got := client.CacheLen(); got > 4 {
		t.Errorf("CacheLen = %d, want at most 4", got)
	}
	if got := client.Cached("Player0"); got != nil {
		t.Errorf("Cached(Player0) = %v, want nil", got)
	}
	newest := client.Cached("Player2")
	if newest == nil || newest.Name != "Player2" {
		t.Errorf("Cached(Player2) = %v, want Player2", newest)
	}
}

func TestCachedLookupDoesNotScanOtherPlayers(t *testing.T) {
	client, _ := newTestClient(t, nil)
	now := time.Now()
	client.now = func() time.Time { return now }
	client.NewPlayer("Stale", strings.Repeat("b", 32), time.Time{})
	now = now.Add(CacheTTL)
	player := client.NewPlayer("Player", testUUID, time.Time{})
	got, err := client.Get(t.Context(), "Player")
	if err != nil || got != player {
		t.Fatalf("Get = %v, %v", got, err)
	}
	// A cleanup would have removed the two keys of the stale player.
	if got := client.CacheLen(); got != 4 {
		t.Errorf("CacheLen = %d, want 4", got)
	}
}

func TestFullCacheDropsExpiredPlayersBeforeEvicting(t *testing.T) {
	client, _ := newTestClient(t, nil)
	client.maxEntries = 4
	now := time.Now()
	client.now = func() time.Time { return now }
	client.NewPlayer("Stale", strings.Repeat("b", 32), time.Time{})
	now = now.Add(CacheTTL / 2)
	fresh := client.NewPlayer("Fresh", strings.Repeat("c", 32), time.Time{})
	now = now.Add(CacheTTL / 2)
	client.NewPlayer("Player", testUUID, time.Time{})
	if got := client.CacheLen(); got != 4 {
		t.Errorf("CacheLen = %d, want 4", got)
	}
	if got := client.Cached("Fresh"); got != fresh {
		t.Errorf("Cached(Fresh) = %v, want the fresh player", got)
	}
	if got := client.Cached("Stale"); got != nil {
		t.Errorf("Cached(Stale) = %v, want nil", got)
	}
}

func TestExpiredReadDropsOnlyTheKeyItRead(t *testing.T) {
	client, _ := newTestClient(t, nil)
	now := time.Now()
	client.now = func() time.Time { return now }
	client.NewPlayer("Player", testUUID, time.Time{})
	now = now.Add(CacheTTL - time.Nanosecond)
	if client.Cached("Player") == nil {
		t.Fatal("the player expired before the TTL")
	}
	now = now.Add(time.Nanosecond)
	if got := client.Cached("Player"); got != nil {
		t.Errorf("Cached = %v at the TTL, want nil", got)
	}
	if got := client.CacheLen(); got != 1 {
		t.Errorf("CacheLen = %d, want 1", got)
	}
}

func TestRenamedKeyKeepsItsPlaceInTheEvictionOrder(t *testing.T) {
	client, _ := newTestClient(t, nil)
	client.maxEntries = 4
	first := strings.Repeat("1", 32)
	second := strings.Repeat("2", 32)
	client.NewPlayer("Shared", first, time.Time{})
	client.NewPlayer("Other", second, time.Time{})
	// The second account takes the first account's name. The name key was set
	// first, so it is still the oldest key after the first UUID.
	taken := client.NewPlayer("Shared", second, time.Time{})
	if got := client.Cached("shared"); got != taken {
		t.Fatalf("Cached(shared) = %v, want the second account", got)
	}
	client.NewPlayer("New", strings.Repeat("3", 32), time.Time{})
	if got := client.Cached(first); got != nil {
		t.Errorf("Cached(first uuid) = %v, want nil", got)
	}
	if got := client.Cached("shared"); got != taken {
		t.Errorf("Cached(shared) = %v, want the second account", got)
	}
	// A fourth account takes the name "New". That adds one key, so exactly the
	// oldest key goes, and that is the shared name, not the second UUID.
	client.NewPlayer("New", strings.Repeat("4", 32), time.Time{})
	if got := client.Cached("shared"); got != nil {
		t.Errorf("Cached(shared) = %v, want nil", got)
	}
	if got := client.Cached(second); got != taken {
		t.Errorf("Cached(second uuid) = %v, want the second account", got)
	}
}

func TestConcurrentRequestsShareTheFetch(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	client, api := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		respond(playerBody)(w, r)
	})
	players := make(chan *Player, 2)
	lookup := func(identifier string) {
		player, err := client.Get(t.Context(), identifier)
		if err != nil {
			t.Errorf("Get(%q): %v", identifier, err)
		}
		players <- player
	}
	go lookup("Player")
	<-started
	go lookup("PLAYER")
	close(release)
	first, second := <-players, <-players
	if first == nil || first != second {
		t.Errorf("the callers got different players: %v and %v", first, second)
	}
	if got := api.getCount(); got != 1 {
		t.Errorf("the API was asked %d times, want 1", got)
	}
}

func TestCancellingOneCallerKeepsTheFetchForAnotherCaller(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	client, api := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		respond(playerBody)(w, r)
	})
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	firstErr := make(chan error, 1)
	go func() {
		_, err := client.Get(firstCtx, "Player")
		firstErr <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the fetch did not start")
	}
	second := make(chan *Player, 1)
	go func() {
		player, err := client.Get(t.Context(), "PLAYER")
		if err != nil {
			t.Errorf("second Get: %v", err)
		}
		second <- player
	}()
	cancelFirst()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("first Get = %v, want context.Canceled", err)
	}
	close(release)
	if player := <-second; player == nil || player.Name != "Player" {
		t.Errorf("second Get = %v, want Player", player)
	}
	if got := api.getCount(); got != 1 {
		t.Errorf("the API was asked %d times, want 1", got)
	}
}

func TestCloseWaitsForAFetchAfterItsCallerIsCancelled(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	client, _ := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		// The server sees the cancelled request as a closed connection.
		<-r.Context().Done()
		close(stopped)
	})
	callerCtx, cancelCaller := context.WithCancel(t.Context())
	callerErr := make(chan error, 1)
	go func() {
		_, err := client.Get(callerCtx, "Player")
		callerErr <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the fetch did not start")
	}
	cancelCaller()
	if err := <-callerErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Get = %v, want context.Canceled", err)
	}
	if got := client.inflight.Len(); got != 1 {
		t.Fatalf("%d fetches in flight after the caller left, want 1", got)
	}
	for range 2 {
		if err := client.Close(t.Context()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	if got := client.inflight.Len(); got != 0 {
		t.Errorf("%d fetches in flight after Close, want 0", got)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("Close did not cancel the request")
	}
}

func TestOldAPITimestampDoesNotExpireTheCache(t *testing.T) {
	client, api := newTestClient(t, nil)
	player := client.NewPlayer("Player", testUUID, time.Now().Add(-30*24*time.Hour))
	got, err := client.Get(t.Context(), "Player")
	if err != nil || got != player {
		t.Errorf("Get = %v, %v, want the cached player", got, err)
	}
	if api.getCount() != 0 {
		t.Errorf("the API was asked %d times, want 0", api.getCount())
	}
}

func TestExpiredCacheFetchesAgain(t *testing.T) {
	client, api := newTestClient(t, respond(playerBody))
	now := time.Now()
	client.now = func() time.Time { return now }
	old := client.NewPlayer("Player", testUUID, time.Time{})
	now = now.Add(CacheTTL)
	got, err := client.Get(t.Context(), "Player")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got == old {
		t.Error("Get returned the expired player")
	}
	if api.getCount() != 1 {
		t.Errorf("the API was asked %d times, want 1", api.getCount())
	}
}

func TestMissingPlayerKeepsThePublicError(t *testing.T) {
	client, api := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := client.Get(t.Context(), "missing")
	var notFound *NotFoundError
	if !errors.As(err, &notFound) || notFound.Identifier != "missing" || !IsNotFound(err) {
		t.Errorf("Get = %v, want a NotFoundError for missing", err)
	}
	if IsLookupError(err) {
		t.Error("a missing player is reported as a lookup error")
	}
	if got := api.gets; !slices.Equal(got, []string{"/mojang/player/missing"}) {
		t.Errorf("requested %v", got)
	}
}

func TestGetSendsTheIdentifierAsGiven(t *testing.T) {
	client, api := newTestClient(t, respond(playerBody))
	const dashed string = "AAAAAAAA-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	player, err := client.Get(t.Context(), dashed)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if player.Name != "Player" || player.ID != testUUID {
		t.Errorf("player = %+v", player)
	}
	if got := api.gets; !slices.Equal(got, []string{"/mojang/player/" + dashed}) {
		t.Errorf("requested %v", got)
	}
	if client.Cached("player") != player || client.Cached(testUUID) != player {
		t.Error("the fetched player is not cached under its name and UUID")
	}
}

func TestServerErrorIsAStatusError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := client.Get(t.Context(), "Player")
	if !httpx.IsStatus(err, http.StatusForbidden) {
		t.Errorf("Get = %v, want a 403 status error", err)
	}
	if IsNotFound(err) || IsLookupError(err) {
		t.Errorf("a 403 is reported as %v", err)
	}
}

func TestBulkReportsAnUnreadablePlayerAsALookupError(t *testing.T) {
	client, _ := newTestClient(t, respond(
		`{"players":[{"id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","name":"Other","lastUpdated":"soon"}]}`))
	_, err := client.Bulk(t.Context(), []string{strings.Repeat("b", 32)})
	var lookup *LookupError
	if !errors.As(err, &lookup) {
		t.Fatalf("Bulk = %v, want a LookupError", err)
	}
	if lookup.Message != "The player API returned an unreadable player in a bulk answer." {
		t.Errorf("message = %q", lookup.Message)
	}
}

func TestBulkUsesBothUUIDAndNameKeys(t *testing.T) {
	client, api := newTestClient(t, respond(`{"players":[`+playerBody+`]}`))
	players, err := client.Bulk(t.Context(), []string{testUUID, "PLAYER", "PLAYER"})
	if err != nil {
		t.Fatalf("Bulk: %v", err)
	}
	if len(players) != 2 || players[testUUID] == nil || players["player"] == nil {
		t.Errorf("Bulk keys = %v, want the uuid and player", keysOf(players))
	}
	if players[testUUID] != players["player"] {
		t.Error("the two keys hold different players")
	}
	// The player API takes a bare list and rejects an object with a 422.
	want := [][]string{{testUUID, "player"}}
	if got := api.postBodies(); len(got) != 1 || !slices.Equal(got[0], want[0]) {
		t.Errorf("bulk bodies = %v, want %v", got, want)
	}
}

func TestBulkKeysAUUIDAsGivenAndANameInLowercase(t *testing.T) {
	client, _ := newTestClient(t, respond(`{"players":[`+playerBody+`]}`))
	const dashed string = "AAAAAAAA-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	players, err := client.Bulk(t.Context(), []string{dashed, "Player", "Unknown"})
	if err != nil {
		t.Fatalf("Bulk: %v", err)
	}
	if got := keysOf(players); !slices.Equal(got, []string{dashed, "player"}) {
		t.Errorf("Bulk keys = %v, want [%s player]", got, dashed)
	}
}

func TestBulkUsesTheCacheBeforeTheAPI(t *testing.T) {
	client, api := newTestClient(t, respond(`{"players":[]}`))
	cached := client.NewPlayer("Player", testUUID, time.Time{})
	players, err := client.Bulk(t.Context(), []string{"player", "other"})
	if err != nil {
		t.Fatalf("Bulk: %v", err)
	}
	if len(players) != 1 || players["player"] != cached {
		t.Errorf("Bulk = %v, want the cached player only", keysOf(players))
	}
	if got := api.postBodies(); len(got) != 1 || !slices.Equal(got[0], []string{"other"}) {
		t.Errorf("bulk bodies = %v, want [[other]]", got)
	}
}

func TestBulkSplitsLargeLookupsAndSkipsInvalidIdentifiers(t *testing.T) {
	client, api := newTestClient(t, respond(`{"failed":[],"players":[]}`))
	names := make([]string, 0, BulkLimit+3)
	for index := range BulkLimit + 1 {
		names = append(names, fmt.Sprintf("p%d", index))
	}
	names = append(names, "../ranks", strings.Repeat("a", 17))
	if _, err := client.Bulk(t.Context(), names); err != nil {
		t.Fatalf("Bulk: %v", err)
	}
	bodies := api.postBodies()
	if len(bodies) != 2 || len(bodies[0]) != BulkLimit || len(bodies[1]) != 1 {
		sizes := make([]int, len(bodies))
		for i, body := range bodies {
			sizes[i] = len(body)
		}
		t.Fatalf("bulk sizes = %v, want [%d 1]", sizes, BulkLimit)
	}
	for _, body := range bodies {
		if slices.Contains(body, "../ranks") {
			t.Error("an invalid identifier reached the API")
		}
	}
}

func TestEmptyBulkDoesNotFetch(t *testing.T) {
	client, api := newTestClient(t, nil)
	players, err := client.Bulk(t.Context(), nil)
	if err != nil || len(players) != 0 {
		t.Errorf("Bulk = %v, %v, want an empty map", players, err)
	}
	if got := api.postBodies(); len(got) != 0 {
		t.Errorf("the API was asked %d times, want 0", len(got))
	}
}

func TestBulkAnswerWithoutAPlayersListIsAnAnswerError(t *testing.T) {
	for _, body := range []string{`{"players":{}}`, `{"Players":[]}`, `{}`, `[]`, `null`, `not json`} {
		t.Run(body, func(t *testing.T) {
			client, _ := newTestClient(t, respond(body))
			_, err := client.Bulk(t.Context(), []string{"Player"})
			var answer *AnswerError
			if !errors.As(err, &answer) {
				t.Fatalf("Bulk = %v, want an AnswerError", err)
			}
			if body != `not json` && answer.Message != "The player API did not return a players list." {
				t.Errorf("message = %q", answer.Message)
			}
		})
	}
}

func TestBulkStatusErrorReachesTheCaller(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
	})
	_, err := client.Bulk(t.Context(), []string{"Player"})
	if !httpx.IsStatus(err, http.StatusUnprocessableEntity) {
		t.Errorf("Bulk = %v, want a 422 status error", err)
	}
}

func TestInvalidIdentifiersNeverReachTheAPI(t *testing.T) {
	client, api := newTestClient(t, nil)
	for _, identifier := range []string{"../ranks/counts", "a?b", strings.Repeat("a", 17), ""} {
		_, err := client.Get(t.Context(), identifier)
		var notFound *NotFoundError
		if !errors.As(err, &notFound) || notFound.Identifier != identifier {
			t.Errorf("Get(%q) = %v, want a NotFoundError", identifier, err)
		}
	}
	if api.getCount() != 0 {
		t.Errorf("the API was asked %d times, want 0", api.getCount())
	}
}

func TestIsValidIdentifier(t *testing.T) {
	// The expected values come from the Python bot's is_valid_identifier.
	tests := []struct {
		identifier string
		want       bool
	}{
		{"Some_Player1", true},
		{"AAAAAAAA-aaaa-aaaa-aaaa-aaaaaaaaaaaa", true},
		{"../ranks/counts", false},
		{"a?b", false},
		{strings.Repeat("a", 17), false},
		{"", false},
		{"a-b", false},
		{"-----" + strings.Repeat("a", 32), true},
		{strings.Repeat("a", 32) + "\n", false},
		{"abc\n", false},
		{"é", false},
		{strings.Repeat("a", 16), true},
		{strings.Repeat("g", 32), false},
	}
	for _, test := range tests {
		if got := IsValidIdentifier(test.identifier); got != test.want {
			t.Errorf("IsValidIdentifier(%q) = %v, want %v", test.identifier, got, test.want)
		}
	}
	if got := NormalizeIdentifier("AAAA-bbbb"); got != "aaaabbbb" {
		t.Errorf("NormalizeIdentifier = %q", got)
	}
}

func TestUnreadableAnswerIsNotReportedAsAMissingPlayer(t *testing.T) {
	for _, body := range []string{`{"error":"down"}`, `[]`, `null`, `<html>`} {
		t.Run(body, func(t *testing.T) {
			client, _ := newTestClient(t, respond(body))
			_, err := client.Get(t.Context(), "Player")
			var lookup *LookupError
			if !errors.As(err, &lookup) {
				t.Fatalf("Get = %v, want a LookupError", err)
			}
			if lookup.Message != "The player API returned an unreadable answer for Player." {
				t.Errorf("message = %q", lookup.Message)
			}
			if IsNotFound(err) {
				t.Error("an API fault is reported as a missing player")
			}
		})
	}
}

func TestParsePlayer(t *testing.T) {
	// The expected values come from MojangPlayer.from_dict and to_dict in the
	// Python bot. "now" stands for the current time.
	const now int64 = math.MinInt64
	tests := []struct {
		raw         string
		wantID      string
		wantName    string
		lastUpdated int64
		wantErr     string
	}{
		{raw: `{"id":"A1","name":"N"}`, wantID: "A1", wantName: "N", lastUpdated: now},
		{raw: `{"uuid":"A1","username":"N"}`, wantID: "A1", wantName: "N", lastUpdated: now},
		{raw: `{"id":null,"uuid":"A1","name":"N"}`, wantErr: "The player object needs an id and a name."},
		{raw: `{"id":"","name":"N"}`, wantErr: "The player object needs an id and a name."},
		{raw: `{"id":"a","name":5}`, wantErr: "The player object needs an id and a name."},
		{raw: `[]`, wantErr: "Expected a player object."},
		{raw: `null`, wantErr: "Expected a player object."},
		{raw: `"x"`, wantErr: "Expected a player object."},
		{raw: `{"id":"a","name":"N","lastUpdated":0}`, wantID: "a", wantName: "N", lastUpdated: now},
		{raw: `{"id":"a","name":"N","lastUpdated":0.0}`, wantID: "a", wantName: "N", lastUpdated: now},
		{raw: `{"id":"a","name":"N","lastUpdated":null}`, wantID: "a", wantName: "N", lastUpdated: now},
		{raw: `{"id":"a","name":"N","lastUpdated":""}`, wantID: "a", wantName: "N", lastUpdated: now},
		{raw: `{"id":"a","name":"N","lastUpdated":[]}`, wantID: "a", wantName: "N", lastUpdated: now},
		{raw: `{"id":"a","name":"N","lastUpdated":{}}`, wantID: "a", wantName: "N", lastUpdated: now},
		{raw: `{"id":"a","name":"N","lastUpdated":false}`, wantID: "a", wantName: "N", lastUpdated: now},
		{raw: `{"id":"a","name":"N","lastUpdated":true}`, wantID: "a", wantName: "N", lastUpdated: 1},
		{raw: `{"id":"a","name":"N","lastUpdated":1700000000}`, wantID: "a", wantName: "N", lastUpdated: 1700000000},
		{raw: `{"id":"a","name":"N","lastUpdated":1700000000.5}`, wantID: "a", wantName: "N", lastUpdated: 1700000000},
		{raw: `{"id":"a","name":"N","lastUpdated":1700000000.9999996}`, wantID: "a", wantName: "N", lastUpdated: 1700000001},
		{raw: `{"id":"a","name":"N","lastUpdated":-1.5}`, wantID: "a", wantName: "N", lastUpdated: -1},
		{raw: `{"id":"a","name":"N","lastUpdated":253402300799}`, wantID: "a", wantName: "N", lastUpdated: 253402300799},
		{raw: `{"id":"a","name":"N","lastUpdated":-62135596800}`, wantID: "a", wantName: "N", lastUpdated: -62135596800},
		{raw: `{"id":"a","name":"N","lastUpdated":"soon"}`, wantErr: "lastUpdated must be a number."},
		{raw: `{"id":"a","name":"N","lastUpdated":[1]}`, wantErr: "lastUpdated must be a number."},
		{raw: `{"id":"a","name":"N","lastUpdated":1e30}`, wantErr: "lastUpdated is out of range."},
		{raw: `{"id":"a","name":"N","lastUpdated":253402300800}`, wantErr: "lastUpdated is out of range."},
		{raw: `{"id":"a","name":"N","lastUpdated":-62135596801}`, wantErr: "lastUpdated is out of range."},
		{raw: `{"id":"a","name":"N","lastUpdated":1700000000000}`, wantErr: "lastUpdated is out of range."},
	}
	for _, test := range tests {
		t.Run(test.raw, func(t *testing.T) {
			client, _ := newTestClient(t, nil)
			fixed := time.Unix(1796938971, 0)
			client.now = func() time.Time { return fixed }
			player, err := client.parsePlayer([]byte(test.raw))
			if test.wantErr != "" {
				if err == nil || err.Error() != test.wantErr {
					t.Fatalf("err = %v, want %q", err, test.wantErr)
				}
				if client.CacheLen() != 0 {
					t.Error("an unreadable player was cached")
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePlayer: %v", err)
			}
			if player.ID != test.wantID || player.Name != test.wantName {
				t.Errorf("player = %q %q, want %q %q", player.ID, player.Name, test.wantID, test.wantName)
			}
			want := test.lastUpdated
			if want == now {
				want = fixed.Unix()
			}
			encoded, err := json.Marshal(player)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			wantJSON := fmt.Sprintf(`{"id":%q,"name":%q,"lastUpdated":%d}`, test.wantID, test.wantName, want)
			if string(encoded) != wantJSON {
				t.Errorf("JSON = %s, want %s", encoded, wantJSON)
			}
			if player.LastUpdated.Location() != time.UTC {
				t.Errorf("LastUpdated is in %v, want UTC", player.LastUpdated.Location())
			}
		})
	}
}

func TestAvatar(t *testing.T) {
	client, _ := newTestClient(t, nil)
	player := client.NewPlayer("P", "abc", time.Time{})
	if got := player.Avatar(); got != "https://cravatar.eu/helmavatar/abc/600.png" {
		t.Errorf("Avatar = %q", got)
	}
}

func TestClearCache(t *testing.T) {
	client, _ := newTestClient(t, nil)
	client.NewPlayer("Player", testUUID, time.Time{})
	client.ClearCache()
	if client.CacheLen() != 0 || client.Cached("Player") != nil {
		t.Error("ClearCache left a player behind")
	}
}

func keysOf(players map[string]*Player) []string {
	keys := make([]string, 0, len(players))
	for key := range players {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
