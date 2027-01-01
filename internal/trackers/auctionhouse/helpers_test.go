package auctionhouse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// testItems is the item catalog of tests/support.py.
const testItems string = `[
	{"id": "TEST_MEMENTO", "name": "Test Memento", "category": "MEMENTO", "material": "PAPER"},
	{"id": "TEST_HELMET", "name": "Test Helmet", "material": "LEATHER_HELMET", "category": "HELMET", "color": "1,2,3"}
]`

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func testCatalog(t testing.TB) *catalog.Catalog {
	t.Helper()
	items, err := catalog.ValidateItems([]byte(`{"items": ` + testItems + `}`))
	if err != nil {
		t.Fatal(err)
	}
	// The catalog never makes a request here: Initialize fills it.
	c := catalog.New(httpx.New("http://127.0.0.1:1", quiet), quiet)
	if err := c.Initialize(items); err != nil {
		t.Fatal(err)
	}
	return c
}

func testDB(t testing.TB) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "skypixel.db"), "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// fakePlayers answers every lookup with one name, or with err.
type fakePlayers struct {
	mu    sync.Mutex
	name  string
	err   error
	calls []string
}

func (f *fakePlayers) Get(_ context.Context, identifier string) (*mojang.Player, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, identifier)
	if f.err != nil {
		return nil, f.err
	}
	return &mojang.Player{Name: f.name, ID: identifier}, nil
}

// fakeRanks answers every rank lookup with one rank name, or with err.
type fakeRanks struct {
	rankname string
	err      error
}

func (f *fakeRanks) Rankname(context.Context, string) (string, error) {
	return f.rankname, f.err
}

// poiSet is a fixed POI set.
type poiSet map[string]bool

func (s poiSet) Contains(uuid string) bool { return s[uuid] }

// fakeUploads records queued documents. Its errors fail each call.
type fakeUploads struct {
	mu         sync.Mutex
	docs       []bson.D
	appendErrs []error
	flushErr   error
	closeErr   error
	appends    int
	flushes    int
	closes     int
	// onFlush runs at the start of Flush.
	onFlush func()
	saveErr error
}

func (f *fakeUploads) Save(context.Context) error { return f.saveErr }

func (f *fakeUploads) Append(doc bson.D) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appends++
	if len(f.appendErrs) > 0 {
		err := f.appendErrs[0]
		f.appendErrs = f.appendErrs[1:]
		if err != nil {
			return err
		}
	}
	f.docs = append(f.docs, doc)
	return nil
}

func (f *fakeUploads) Flush(context.Context) error {
	if f.onFlush != nil {
		f.onFlush()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushes++
	return f.flushErr
}

func (f *fakeUploads) Close(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	return f.closeErr
}

func (f *fakeUploads) ids() []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []any
	for _, doc := range f.docs {
		id, _ := lookup(doc, "_id")
		ids = append(ids, id)
	}
	return ids
}

// fakeSource serves scripted pages. Each call takes the next response from
// its list; an empty list fails the call.
type fakeSource struct {
	mu          sync.Mutex
	active      map[int][]response
	ended       []response
	activeCalls []int
	endedCalls  int
}

type response struct {
	page *Page
	err  error
	// wait, when set, blocks the call until it is closed or ctx ends.
	wait chan struct{}
}

var errNoResponse = errors.New("no scripted response")

func newFakeSource() *fakeSource { return &fakeSource{active: map[int][]response{}} }

func (f *fakeSource) addActive(number int, responses ...response) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active[number] = append(f.active[number], responses...)
}

func (f *fakeSource) Active(ctx context.Context, number int) (*Page, error) {
	f.mu.Lock()
	f.activeCalls = append(f.activeCalls, number)
	queue := f.active[number]
	if len(queue) == 0 {
		f.mu.Unlock()
		return nil, fmt.Errorf("%w for page %d", errNoResponse, number)
	}
	next := queue[0]
	f.active[number] = queue[1:]
	f.mu.Unlock()
	return next.serve(ctx)
}

func (f *fakeSource) Ended(ctx context.Context) (*Page, error) {
	f.mu.Lock()
	f.endedCalls++
	if len(f.ended) == 0 {
		f.mu.Unlock()
		return nil, errNoResponse
	}
	next := f.ended[0]
	f.ended = f.ended[1:]
	f.mu.Unlock()
	return next.serve(ctx)
}

func (r response) serve(ctx context.Context) (*Page, error) {
	if r.wait != nil {
		select {
		case <-r.wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return r.page, r.err
}

func (f *fakeSource) calls() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	sorted := append([]int(nil), f.activeCalls...)
	sort.Ints(sorted)
	return sorted
}

// fixture is a tracker wired to fakes.
type fixture struct {
	tracker *Tracker
	db      *store.DB
	source  *fakeSource
	active  *fakeUploads
	ended   *fakeUploads
	players *fakePlayers
	ranks   *fakeRanks
	poi     poiSet
	logs    *logtest.Recorder
	clock   *fakeClock
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) set(seconds float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = time.Unix(0, int64(seconds*1e9))
}

type fixtureOptions struct {
	db              *store.DB
	pageConcurrency int
	itemCacheSize   int
	// now is the clock in seconds. 0 means the real time.
	now float64
}

func newFixture(t testing.TB, options fixtureOptions) *fixture {
	t.Helper()
	db := options.db
	if db == nil {
		db = testDB(t)
	}
	recorder, logger := logtest.New()
	f := &fixture{
		db:      db,
		source:  newFakeSource(),
		active:  &fakeUploads{},
		ended:   &fakeUploads{},
		players: &fakePlayers{name: "Seller"},
		ranks:   &fakeRanks{rankname: "§c[ADMIN] Special"},
		poi:     poiSet{},
		logs:    recorder,
		clock:   &fakeClock{now: time.Now()},
	}
	if options.now != 0 {
		f.clock.set(options.now)
	}
	tracker, err := New(context.Background(), Deps{
		DB: db,
		// The tests replace the HTTP source, so this client is never used.
		HTTP:            httpx.New("http://127.0.0.1:1", quiet),
		Catalog:         testCatalog(t),
		Players:         f.players,
		Ranks:           f.ranks,
		POI:             f.poi,
		ActiveUploads:   f.active,
		EndedUploads:    f.ended,
		Logger:          logger,
		PageConcurrency: options.pageConcurrency,
		ItemCacheSize:   options.itemCacheSize,
		Now:             f.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	tracker.source = f.source
	// The scanning tests use empty item data, as the Python tests patched
	// decode_items to return one empty item per auction.
	tracker.decode = func(string) (nbt.Compound, error) { return nbt.Compound{}, nil }
	f.tracker = tracker
	return f
}

func (f *fixture) setCursors(active, ended int64) {
	f.tracker.mu.Lock()
	defer f.tracker.mu.Unlock()
	f.tracker.lastActive, f.tracker.lastEnded = active, ended
}

// mustJSON parses a JSON text into the tracker's value model.
func mustJSON(t testing.TB, text string) any {
	t.Helper()
	value, err := parseJSON([]byte(text))
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return value
}

// toNBT converts a JSON value into the values the NBT decoder returns.
func toNBT(value any) any {
	switch v := value.(type) {
	case bson.D:
		out := make(nbt.Compound, len(v))
		for i, entry := range v {
			out[i] = bson.E{Key: entry.Key, Value: toNBT(entry.Value)}
		}
		return out
	case bson.A:
		out := make(nbt.List, len(v))
		for i, entry := range v {
			out[i] = toNBT(entry)
		}
		return out
	}
	return value
}

// jsonModel converts upload documents into the JSON value model so they
// compare with parsed Python output. Key order is kept.
func jsonModel(value any) any {
	switch v := value.(type) {
	case bson.D:
		out := make(bson.D, len(v))
		for i, entry := range v {
			out[i] = bson.E{Key: entry.Key, Value: jsonModel(entry.Value)}
		}
		return out
	case nbt.Compound:
		return jsonModel(bson.D(v))
	case bson.A:
		out := make(bson.A, len(v))
		for i, entry := range v {
			out[i] = jsonModel(entry)
		}
		return out
	case nbt.List:
		return jsonModel(bson.A(v))
	case []int:
		out := make(bson.A, len(v))
		for i, entry := range v {
			out[i] = entry
		}
		return out
	}
	return value
}

// unordered converts a parsed JSON value into maps, for comparing objects
// whose key order does not matter.
func unordered(value any) any {
	switch v := value.(type) {
	case bson.D:
		out := make(map[string]any, len(v))
		for _, entry := range v {
			out[entry.Key] = unordered(entry.Value)
		}
		return out
	case bson.A:
		out := make([]any, len(v))
		for i, entry := range v {
			out[i] = unordered(entry)
		}
		return out
	}
	return value
}

// deepEqual is reflect.DeepEqual that also treats two NaNs as equal.
func deepEqual(a, b any) bool {
	if fa, ok := a.(float64); ok {
		if fb, ok := b.(float64); ok && math.IsNaN(fa) && math.IsNaN(fb) {
			return true
		}
	}
	switch va := a.(type) {
	case bson.D:
		vb, ok := b.(bson.D)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if va[i].Key != vb[i].Key || !deepEqual(va[i].Value, vb[i].Value) {
				return false
			}
		}
		return true
	case bson.A:
		vb, ok := b.(bson.A)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !deepEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}

// embedJSON returns an embed as a parsed, unordered JSON value.
func embedJSON(t testing.TB, embed any) any {
	t.Helper()
	data, err := json.Marshal(embed)
	if err != nil {
		t.Fatal(err)
	}
	return unordered(mustJSON(t, string(data)))
}

// takeCurrentBid removes the Current Bid field from an embed, so the rest can
// be compared with the Python embed, which has no such field. It checks that
// the field is there for an auction and not for a BIN, and what it shows.
func takeCurrentBid(t testing.TB, embed any, want string) any {
	t.Helper()
	fields, _ := embed.(map[string]any)["fields"].([]any)
	auction, found := false, false
	var rest []any
	for _, value := range fields {
		field := value.(map[string]any)
		switch field["name"] {
		case "Auction End":
			auction = true
		case embeds.CurrentBidField:
			found = true
			if field["value"] != want || field["inline"] != true {
				t.Errorf("Current Bid field = %v, want %q", field, want)
			}
			continue
		}
		rest = append(rest, value)
	}
	if auction != found {
		t.Errorf("auction embed = %v, has a Current Bid field = %v", auction, found)
	}
	if found {
		embed.(map[string]any)["fields"] = rest
	}
	return embed
}

func get(doc bson.D, key string) any {
	value, _ := lookup(doc, key)
	return value
}

// testPage builds a page like the Python scanning tests' page helper: each
// auction has a UUID "<page>-<index>", a start time, and empty item data.
func testPage(number int, starts []int64, updated int64) *Page {
	page := &Page{LastUpdated: updated, TotalPages: 3, HasTotalPages: true}
	for i, start := range starts {
		page.auctions = append(page.auctions, newAuction(bson.D{
			{Key: "uuid", Value: fmt.Sprintf("%d-%d", number, i)},
			{Key: "start", Value: int(start)},
			{Key: "item_bytes", Value: ""},
		}))
	}
	return page
}
