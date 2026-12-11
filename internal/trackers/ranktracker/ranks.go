// Package ranktracker follows the players who hold Hypixel's special ranks.
// It announces rank and name changes, keeps the rank stat channel names up to
// date, and checks a short watchlist of players more often. It is the Go port
// of skypixel/trackers/ranktracker.py.
//
// The rank API helpers that other trackers share live on Ranks. The /ranks
// command lives in internal/commands/rankviews, because commands need
// internal/bot and trackers must not import it.
package ranktracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// LoggerName is the Python module's logger name.
const LoggerName string = "skypixel.trackers.ranktracker"

const (
	// ListCacheTTL is how long fetched rank lists stay fresh. It is below the
	// tracker's poll interval so every poll fetches again.
	ListCacheTTL time.Duration = 180 * time.Second
	// StatusMaxAge is how old cached rank lists may be for the bot status.
	// The status only shows a count, so it accepts lists up to two polls old
	// instead of calling the counts endpoint between polls.
	StatusMaxAge time.Duration = 600 * time.Second
)

// API paths under the RagingEnby API base URL.
const (
	listsPath    = "/hypixel/ranks"
	countsPath   = "/hypixel/ranks/counts"
	rawPath      = "/hypixel/ranks/raw"
	ranknamePath = "/hypixel/rank/"
)

// listRetryStatuses are httpx.DefaultRetryStatuses without 429. A 429 from
// the rank list endpoint makes the tracker use the raw UUID lists instead of
// waiting.
func listRetryStatuses() []int { return []int{500, 502, 503, 504} }

// Errors for answers that are not what the rank API documents. Python raised
// ValueError with these messages.
var (
	ErrBadRankname = errors.New("the rank API did not return a rank name")
	ErrBadCounts   = errors.New("the rank API did not return rank counts")
	ErrBadList     = errors.New("the rank API did not return a player list")
	ErrBadLists    = errors.New("the rank API did not return player lists")
	ErrBadRawLists = errors.New("the raw rank API did not return UUID lists")
)

// Player is one player in a rank list from the rank API.
type Player struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Lists maps each rank to its players, in the API's order.
type Lists = store.Map[[]Player]

// PlayerRank is the rank and name of one player. The tracker state keys it by
// UUID, as ranks.json did.
type PlayerRank struct {
	Rank string `json:"rank"`
	Name string `json:"name"`
}

// RankCount is one rank's player count.
type RankCount struct {
	Rank  string
	Count int64
}

// Ranks holds the rank API helpers that the rank, auction, and status
// trackers share: the rank list cache, the shared rank name lookups, and the
// UUIDs of the players of interest. Python kept these as module globals.
// Ranks is safe for concurrent use.
type Ranks struct {
	http   *httpx.Client
	logger *slog.Logger
	// now returns the current time. Its monotonic reading drives the cache,
	// as time.monotonic() did. Tests replace it.
	now func() time.Time

	ranknames *mojang.SharedRequests[string]

	// fetchSlot is held while the lists are read or fetched, like Python's
	// RANK_LIST_CACHE_LOCK, so callers that arrive during a fetch share it.
	fetchSlot chan struct{}

	mu sync.Mutex
	// cache is nil when no lists are cached. Its maps are never changed.
	cache *Lists
	// cachedAt is the zero time when the cache is stale.
	cachedAt   time.Time
	generation uint64

	// poi is the set of players of interest. It is replaced, never changed,
	// so reads need no lock. poiMu orders the writers.
	poi   atomic.Pointer[map[string]struct{}]
	poiMu sync.Mutex
}

// NewRanks returns the helpers. client sends the API requests.
func NewRanks(client *httpx.Client, logger *slog.Logger) *Ranks {
	if logger == nil {
		logger = slog.Default()
	}
	r := &Ranks{
		http:      client,
		logger:    logging.Named(logger, LoggerName),
		now:       time.Now,
		ranknames: mojang.NewSharedRequests[string]("rankname"),
		fetchSlot: make(chan struct{}, 1),
	}
	empty := map[string]struct{}{}
	r.poi.Store(&empty)
	return r
}

// Close cancels the rank name lookups in flight and waits for them.
func (r *Ranks) Close(ctx context.Context) error {
	return r.ranknames.Close(ctx)
}

// FormatRank returns the rank's tag, such as [YOUTUBE].
func (r *Ranks) FormatRank(rank string) string { return FormatRank(rank) }

// FormatRank returns the rank's tag, such as [YOUTUBE] or [PIG+++]. Staff
// shows as [ዞ].
func FormatRank(rank string) string {
	if strings.ToLower(rank) == "staff" {
		return "[ዞ]"
	}
	rank = strings.ReplaceAll(rank, "_plus", "+")
	rank = strings.ReplaceAll(rank, "_", " ")
	return "[" + strings.ToUpper(rank) + "]"
}

func (r *Ranks) url(path string) string { return r.http.APIURL() + path }

// Rankname returns a player's formatted rank and name, such as
// "§c[ADMIN] Player". Callers that ask for the same player at once share one
// request, because Hypixel answers a second lookup of the same player within
// a short window with a 429, which the API passes on.
//
// An identifier that is not a username or UUID returns a
// *mojang.NotFoundError without asking the API, as does a 404.
func (r *Ranks) Rankname(ctx context.Context, identifier string) (string, error) {
	if !mojang.IsValidIdentifier(identifier) {
		return "", &mojang.NotFoundError{Identifier: identifier}
	}
	return r.ranknames.Run(ctx, mojang.NormalizeIdentifier(identifier), func(ctx context.Context) (string, error) {
		return r.fetchRankname(ctx, identifier)
	})
}

func (r *Ranks) fetchRankname(ctx context.Context, identifier string) (string, error) {
	response, err := r.http.Get(ctx, r.url(ranknamePath+identifier))
	if err != nil {
		return "", err
	}
	if response.Status == http.StatusNotFound {
		return "", &mojang.NotFoundError{Identifier: identifier}
	}
	if err := response.Check(); err != nil {
		return "", err
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body, &body); err != nil {
		if json.Valid(response.Body) {
			// Valid JSON that is not an object.
			return "", ErrBadRankname
		}
		return "", fmt.Errorf("decode %s: %w", httpx.SafeURL(response.URL), err)
	}
	// A pointer tells JSON null apart from text. Python accepted only a str.
	var rankname *string
	if raw, ok := body["rankname"]; !ok || json.Unmarshal(raw, &rankname) != nil || rankname == nil {
		return "", ErrBadRankname
	}
	return *rankname, nil
}

// RankCountList returns each rank's player count, largest first. Ranks with
// the same count keep the API's order.
func (r *Ranks) RankCountList(ctx context.Context) ([]RankCount, error) {
	body, err := r.getBody(ctx, r.url(countsPath), nil)
	if err != nil {
		return nil, err
	}
	var data store.Map[json.RawMessage]
	if err := json.Unmarshal(body, &data); err != nil {
		if json.Valid(body) {
			return nil, ErrBadCounts
		}
		return nil, err
	}
	counts := make([]RankCount, 0, data.Len())
	for rank, raw := range data.All() {
		count, ok := pyInt(raw)
		if !ok {
			return nil, ErrBadCounts
		}
		counts = append(counts, RankCount{Rank: rank, Count: count})
	}
	r.logger.Debug("rank counts: " + countsRepr(counts))
	slices.SortStableFunc(counts, func(a, b RankCount) int {
		switch {
		case a.Count > b.Count:
			return -1
		case a.Count < b.Count:
			return 1
		}
		return 0
	})
	return counts, nil
}

// RankCounts returns each rank's player count. The status tracker uses it
// when no fresh rank lists are cached.
func (r *Ranks) RankCounts(ctx context.Context) (map[string]int64, error) {
	list, err := r.RankCountList(ctx)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(list))
	for _, count := range list {
		counts[count.Rank] = count.Count
	}
	return counts, nil
}

// pyInt reads a JSON value that Python's isinstance(value, int) accepts: an
// integer literal, or true or false, which are ints in Python.
func pyInt(raw json.RawMessage) (int64, bool) {
	text := string(bytes.TrimSpace(raw))
	switch text {
	case "true":
		return 1, true
	case "false":
		return 0, true
	}
	count, err := strconv.ParseInt(text, 10, 64)
	return count, err == nil
}

// countsRepr prints counts like a Python dict for the debug log.
func countsRepr(counts []RankCount) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, count := range counts {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyRepr(count.Rank))
		b.WriteString(": ")
		b.WriteString(strconv.FormatInt(count.Count, 10))
	}
	b.WriteByte('}')
	return b.String()
}

func pyRepr(text string) string {
	if strings.Contains(text, "'") && !strings.Contains(text, `"`) {
		return `"` + text + `"`
	}
	return "'" + strings.ReplaceAll(text, "'", `\'`) + "'"
}

// CachedRankCount returns a rank's player count from rank lists fetched in
// the last StatusMaxAge, and false when there are none. A rank missing from
// the lists counts 0.
func (r *Ranks) CachedRankCount(rank string) (int64, bool) {
	lists := r.fresh(StatusMaxAge)
	if lists == nil {
		return 0, false
	}
	players, _ := lists.Get(rank)
	return int64(len(players)), true
}

// fresh returns the cached lists when they are younger than maxAge.
func (r *Ranks) fresh(maxAge time.Duration) *Lists {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil || r.cachedAt.IsZero() || r.now().Sub(r.cachedAt) >= maxAge {
		return nil
	}
	return r.cache
}

// Invalidate makes the next read fetch the lists again, even when a fetch is
// running now: that fetch's result is returned but not kept as fresh.
func (r *Ranks) Invalidate() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cache = nil
	r.generation++
}

// RankList returns the players who hold one special rank.
func (r *Ranks) RankList(ctx context.Context, rank string) ([]Player, error) {
	body, err := r.getBody(ctx, r.url(listsPath+"/"+rank), nil)
	if err != nil {
		return nil, err
	}
	var wire []*wirePlayer
	if err := json.Unmarshal(body, &wire); err != nil {
		if json.Valid(body) {
			return nil, ErrBadList
		}
		return nil, err
	}
	players, ok := toPlayers(wire)
	if !ok {
		return nil, ErrBadList
	}
	return players, nil
}

// RankLists returns every special rank's players. The lists are cached for
// ListCacheTTL, and callers that arrive during a fetch wait for it instead
// of fetching again. Each caller gets its own copy. The players of interest
// become the players in the lists.
//
// A 429 from the API is returned at once, as an *httpx.StatusError.
func (r *Ranks) RankLists(ctx context.Context) (*Lists, error) {
	select {
	case r.fetchSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.fetchSlot }()
	lists := r.fresh(ListCacheTTL)
	if lists == nil {
		r.mu.Lock()
		generation := r.generation
		r.mu.Unlock()
		fetched, err := r.fetchLists(ctx)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.cache = fetched
		r.cachedAt = time.Time{}
		if generation == r.generation {
			r.cachedAt = r.now()
		}
		r.mu.Unlock()
		lists = fetched
	}
	poi := make(map[string]struct{}, countPlayers(lists))
	result := store.NewMap[[]Player](lists.Len())
	for rank, players := range lists.All() {
		result.Set(rank, slices.Clone(players))
		for _, player := range players {
			poi[player.ID] = struct{}{}
		}
	}
	r.setPOI(poi)
	return result, nil
}

func (r *Ranks) fetchLists(ctx context.Context) (*Lists, error) {
	body, err := r.getBody(ctx, r.url(listsPath), listRetryStatuses())
	if err != nil {
		return nil, err
	}
	if lists, ok := parsePlainLists(body); ok {
		return lists, nil
	}
	wire, err := decodeObject[[]*wirePlayer](body)
	if err != nil {
		if json.Valid(body) {
			return nil, ErrBadLists
		}
		return nil, err
	}
	if wire.Len() == 0 {
		return nil, ErrBadLists
	}
	lists := store.NewMap[[]Player](wire.Len())
	for rank, players := range wire.All() {
		converted, ok := toPlayers(players)
		if !ok {
			return nil, ErrBadLists
		}
		lists.Set(rank, converted)
	}
	return lists, nil
}

// errNotObject is returned by decodeObject for valid JSON that is not an
// object.
var errNotObject = errors.New("the JSON value is not an object")

// decodeObject decodes a JSON object in its key order, like Python's
// json.loads into a dict: a repeated key keeps its first position and its
// last value. It reads each value once, where json.Unmarshal into a
// store.Map scans the whole body twice more first. That matters for the
// rank lists, which hold every special rank player.
func decodeObject[V any](body []byte) (*store.Map[V], error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, errNotObject
	}
	out := store.NewMap[V](0)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected object key %v", token)
		}
		var value V
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("decode %q: %w", key, err)
		}
		out.Set(key, value)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("data after the JSON object: %w", err)
	}
	return out, nil
}

// wirePlayer tells a missing or null field from an empty one, as Python's
// isinstance checks did.
type wirePlayer struct {
	ID   *string `json:"id"`
	Name *string `json:"name"`
}

// toPlayers checks a decoded player list. A JSON null list or player, or a
// player without a string id and name, fails.
func toPlayers(wire []*wirePlayer) ([]Player, bool) {
	if wire == nil {
		return nil, false
	}
	players := make([]Player, len(wire))
	for i, player := range wire {
		if player == nil || player.ID == nil || player.Name == nil {
			return nil, false
		}
		players[i] = Player{ID: *player.ID, Name: *player.Name}
	}
	return players, true
}

// RawRankLists returns each special rank's player UUIDs without names. The
// tracker uses it when the rank list endpoint answers 429. The players of
// interest become the players in the lists.
func (r *Ranks) RawRankLists(ctx context.Context) (*store.Map[[]string], error) {
	body, err := r.getBody(ctx, r.url(rawPath), nil)
	if err != nil {
		return nil, err
	}
	wire, err := decodeObject[[]*string](body)
	if err != nil {
		if json.Valid(body) {
			return nil, ErrBadRawLists
		}
		return nil, err
	}
	if wire.Len() == 0 {
		return nil, ErrBadRawLists
	}
	lists := store.NewMap[[]string](wire.Len())
	poi := map[string]struct{}{}
	for rank, uuids := range wire.All() {
		if uuids == nil {
			return nil, ErrBadRawLists
		}
		converted := make([]string, len(uuids))
		for i, uuid := range uuids {
			if uuid == nil {
				return nil, ErrBadRawLists
			}
			converted[i] = *uuid
			poi[*uuid] = struct{}{}
		}
		lists.Set(rank, converted)
	}
	r.setPOI(poi)
	return lists, nil
}

// PlayerRanks returns the rank and name of every special rank player, keyed
// by UUID in the API's order. A player listed twice keeps the first place and
// the last rank, as a Python dict comprehension does.
func (r *Ranks) PlayerRanks(ctx context.Context) (*store.Map[PlayerRank], error) {
	lists, err := r.RankLists(ctx)
	if err != nil {
		return nil, err
	}
	ranks := store.NewMap[PlayerRank](countPlayers(lists))
	for rank, players := range lists.All() {
		for _, player := range players {
			ranks.Set(player.ID, PlayerRank{Rank: rank, Name: player.Name})
		}
	}
	return ranks, nil
}

func countPlayers(lists *Lists) int {
	total := 0
	for _, players := range lists.All() {
		total += len(players)
	}
	return total
}

// getBody sends a GET and fails on a 4xx or 5xx status. retryStatuses nil
// means httpx.DefaultRetryStatuses.
func (r *Ranks) getBody(ctx context.Context, url string, retryStatuses []int) ([]byte, error) {
	response, err := r.http.Do(ctx, httpx.Request{Method: http.MethodGet, URL: url, RetryStatuses: retryStatuses})
	if err != nil {
		return nil, err
	}
	if err := response.Check(); err != nil {
		return nil, err
	}
	return response.Body, nil
}

// IsPOI reports whether the player holds a special rank, as far as the last
// rank lists and the saved ranks tell. The auction tracker uses it to flag
// auctions from these players. It needs no lock.
func (r *Ranks) IsPOI(uuid string) bool {
	_, ok := (*r.poi.Load())[uuid]
	return ok
}

// POIUUIDs returns the players of interest in no particular order.
func (r *Ranks) POIUUIDs() []string {
	poi := *r.poi.Load()
	uuids := make([]string, 0, len(poi))
	for uuid := range poi {
		uuids = append(uuids, uuid)
	}
	return uuids
}

// setPOI replaces the players of interest.
func (r *Ranks) setPOI(poi map[string]struct{}) {
	r.poiMu.Lock()
	defer r.poiMu.Unlock()
	r.poi.Store(&poi)
}

// AddPOI adds players to the players of interest.
func (r *Ranks) AddPOI(uuids ...string) {
	r.poiMu.Lock()
	defer r.poiMu.Unlock()
	current := *r.poi.Load()
	poi := make(map[string]struct{}, len(current)+len(uuids))
	for uuid := range current {
		poi[uuid] = struct{}{}
	}
	for _, uuid := range uuids {
		poi[uuid] = struct{}{}
	}
	r.poi.Store(&poi)
}
