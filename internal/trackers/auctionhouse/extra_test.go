package auctionhouse

// Tests for the Go-only parts of the tracker: the page read-ahead, the item
// cache, the HTTP source, the fast JSON string scan, and New's checks. The
// Python tracker had none of these, so there is no Python test to port.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

func TestReadAheadIgnoresUnneededPageError(t *testing.T) {
	f := newFixture(t, fixtureOptions{pageConcurrency: 4})
	first := testPage(0, []int64{1000, 990}, 5000)
	// Page 1 reaches the cursor, so the scan never needs page 2.
	f.source.addActive(1, response{page: testPage(1, []int64{985, 5}, 5000)})
	f.source.addActive(2, response{err: errors.New("page 2 broke")})
	pages, err := f.tracker.activePages(context.Background(), first, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}
	calls := f.source.calls()
	slices.Sort(calls)
	if !slices.Equal(calls, []int{1, 2}) {
		t.Errorf("read pages %v, want [1 2]: page 2 is read ahead", calls)
	}
}

// boundSource serves pages that all start after the cursor and records how
// many reads run at once. Every read waits until limit reads have run
// together once.
type boundSource struct {
	limit    int
	total    int64
	mu       sync.Mutex
	inflight int
	peak     int
	full     chan struct{}
}

func (s *boundSource) Active(ctx context.Context, number int) (*Page, error) {
	s.mu.Lock()
	s.inflight++
	s.peak = max(s.peak, s.inflight)
	if s.inflight == s.limit {
		select {
		case <-s.full:
		default:
			close(s.full)
		}
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inflight--
		s.mu.Unlock()
	}()
	select {
	case <-s.full:
	case <-time.After(5 * time.Second):
		return nil, errors.New("the scan did not read pages at once")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	page := testPage(number, []int64{int64(10_000 - number*10), int64(10_000 - number*10 - 5)}, 5000)
	page.TotalPages = s.total
	return page, nil
}

func (s *boundSource) Ended(context.Context) (*Page, error) { return nil, errNoResponse }

func TestReadAheadStaysWithinPageConcurrency(t *testing.T) {
	f := newFixture(t, fixtureOptions{pageConcurrency: 3})
	source := &boundSource{limit: 3, total: 10, full: make(chan struct{})}
	f.tracker.source = source
	first := testPage(0, []int64{10_000, 9995}, 5000)
	first.TotalPages = 10
	pages, err := f.tracker.activePages(context.Background(), first, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 10 {
		t.Fatalf("got %d pages, want 10", len(pages))
	}
	for i, page := range pages {
		if got := page.auctions[0].start.value; got != 10_000-i*10 {
			t.Errorf("page %d starts at %v, want page %d", i, got, i)
		}
	}
	if source.peak != 3 {
		t.Errorf("at most %d reads ran at once, want 3", source.peak)
	}
}

func TestReadAheadStopsWhenTheScanIsCancelled(t *testing.T) {
	f := newFixture(t, fixtureOptions{pageConcurrency: 4})
	never := make(chan struct{})
	f.source.addActive(1, response{wait: never})
	f.source.addActive(2, response{wait: never})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := f.tracker.activePages(ctx, testPage(0, []int64{1000, 990}, 5000), 10)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context deadline", err)
	}
}

func TestPagesAhead(t *testing.T) {
	textStart := &Page{auctions: []*auction{newAuction(bson.D{{Key: "start", Value: "x"}})}}
	cases := []struct {
		name        string
		concurrency int
		first       *Page
		read        int
		cursor      int64
		want        int
	}{
		{"one at a time", 1, testPage(0, []int64{1000, 900}, 0), 1, 500, 1},
		{"span estimate", 8, testPage(0, []int64{1000, 900}, 0), 1, 500, 4},
		{"estimate above the limit", 3, testPage(0, []int64{1000, 900}, 0), 1, 0, 3},
		{"cursor inside the page", 8, testPage(0, []int64{1000, 900}, 0), 1, 950, 1},
		{"no numeric start", 8, textStart, 1, 0, 8},
		{"zero span", 8, testPage(0, []int64{1000, 1000}, 0), 1, 0, 8},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tracker := &Tracker{pageConcurrency: c.concurrency}
			if got := tracker.pagesAhead(c.first, c.first, c.read, c.cursor); got != c.want {
				t.Errorf("pagesAhead = %d, want %d", got, c.want)
			}
		})
	}
}

func TestItemCacheKeepsTwoGenerations(t *testing.T) {
	cache := newItemCache(2)
	item := func(name string) nbt.Compound { return nbt.Compound{{Key: "name", Value: name}} }
	hit := func(id, itemBytes string) bool {
		_, ok := cache.get(id, itemBytes)
		return ok
	}
	cache.put("a", "A", item("a"))
	cache.put("b", "B", item("b"))
	if got, ok := cache.get("a", "A"); !ok || !reflect.DeepEqual(got, item("a")) {
		t.Fatalf("get a = %v, %v", got, ok)
	}
	if hit("a", "A2") {
		t.Error("changed item data must miss")
	}
	// c fills a new generation; a moves into it when read.
	cache.put("c", "C", item("c"))
	if !hit("a", "A") {
		t.Error("a must survive one rotation")
	}
	// d rotates again: b was not read, so it drops out.
	cache.put("d", "D", item("d"))
	if hit("b", "B") {
		t.Error("b must drop out after two rotations without a read")
	}
	if !hit("c", "C") || !hit("d", "D") {
		t.Error("c and d must still be cached")
	}
	var disabled *itemCache = newItemCache(0)
	if disabled != nil {
		t.Fatal("a cache of size 0 must be off")
	}
	disabled.put("a", "A", item("a"))
	if _, ok := disabled.get("a", "A"); ok {
		t.Error("an off cache must always miss")
	}
}

// recordingDecoder counts the item data it decodes.
type recordingDecoder struct {
	mu    sync.Mutex
	calls []string
}

func (d *recordingDecoder) decode(itemBytes string) (nbt.Compound, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, itemBytes)
	return nbt.Compound{{Key: "tag", Value: nbt.Compound{{Key: "ExtraAttributes", Value: nbt.Compound{{Key: "id", Value: itemBytes}}}}}}, nil
}

func (d *recordingDecoder) decoded() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := slices.Clone(d.calls)
	slices.Sort(out)
	return out
}

func parsedPage(t *testing.T, text string) *Page {
	t.Helper()
	page, err := ParsePage([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestScansReuseDecodedItems(t *testing.T) {
	for _, size := range []int{0, -1} {
		t.Run(fmt.Sprintf("cache size %d", size), func(t *testing.T) {
			f := newFixture(t, fixtureOptions{itemCacheSize: size})
			decoder := &recordingDecoder{}
			f.tracker.decode = decoder.decode
			f.setCursors(1000, 1000)
			ctx := context.Background()
			f.source.addActive(0,
				response{page: parsedPage(t, `{"lastUpdated": 2000, "totalPages": 1, "auctions": [
					{"uuid": "a", "start": 1500, "item_bytes": "A"},
					{"uuid": "b", "start": 1500, "item_bytes": "B"}]}`)},
				// The next snapshot has a bid on both auctions, and b's item
				// data changed.
				response{page: parsedPage(t, `{"lastUpdated": 3000, "totalPages": 1, "auctions": [
					{"uuid": "a", "start": 1500, "last_updated": 2500, "item_bytes": "A"},
					{"uuid": "b", "start": 1500, "last_updated": 2500, "item_bytes": "B2"}]}`)},
			)
			f.source.ended = []response{{page: parsedPage(t, `{"lastUpdated": 3000, "auctions": [
				{"auction_id": "a", "timestamp": 2600, "item_bytes": "A"}]}`)}}
			for range 2 {
				if _, err := f.tracker.scanActive(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.tracker.scanEnded(ctx); err != nil {
				t.Fatal(err)
			}
			want := []string{"A", "B", "B2"}
			if size < 0 {
				want = []string{"A", "A", "A", "B", "B2"}
			}
			if got := decoder.decoded(); !slices.Equal(got, want) {
				t.Errorf("decoded %q, want %q", got, want)
			}
			// The cached item is the same data, so the uploads match.
			if len(f.ended.docs) != 1 {
				t.Fatalf("queued %d ended uploads, want 1", len(f.ended.docs))
			}
			data, _ := lookup(f.ended.docs[0], "item_data")
			if !deepEqual(jsonModel(data), jsonModel(nbt.Compound{{Key: "tag", Value: nbt.Compound{{Key: "ExtraAttributes", Value: nbt.Compound{{Key: "id", Value: "A"}}}}}})) {
				t.Errorf("ended item_data = %v", data)
			}
		})
	}
}

func TestHTTPSourceReadsTheAuctionAPI(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.RequestURI())
		mu.Unlock()
		switch r.URL.Query().Get("page") {
		case "2":
			http.NotFound(w, r)
		case "3":
			_, _ = w.Write([]byte(`{"lastUpdated": 5, "auctions": [`))
		case "4":
			_, _ = w.Write([]byte(`{"lastUpdated": 5, "auctions": 7}`))
		default:
			_, _ = w.Write([]byte(`{"success": true, "lastUpdated": 5, "totalPages": 4, "auctions": [{"uuid": "a", "start": 1}]}`))
		}
	}))
	defer server.Close()
	client := httpx.New("http://127.0.0.1:1", quiet)
	defer client.Close()
	source := httpSource{client: client, activeURL: server.URL + "/active?page=%d", endedURL: server.URL + "/ended"}
	ctx := context.Background()

	page, err := source.Active(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if page.LastUpdated != 5 || page.TotalPages != 4 || page.Len() != 1 {
		t.Errorf("page = %+v", page)
	}
	if _, err := source.Active(ctx, 2); !httpx.IsStatus(err, http.StatusNotFound) {
		t.Errorf("page 2 err = %v, want a 404 status error", err)
	}
	_, err = source.Active(ctx, 3)
	if !errors.Is(err, errJSON) || !strings.HasPrefix(err.Error(), "decode ") {
		t.Errorf("page 3 err = %v, want a JSON error naming the URL", err)
	}
	_, err = source.Active(ctx, 4)
	var dataErr *DataError
	if !errors.As(err, &dataErr) || err.Error() != errNoAuctions.Error() {
		t.Errorf("page 4 err = %v, want %q as Python raised it", err, errNoAuctions)
	}
	if _, err := source.Ended(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"/active?page=1", "/active?page=2", "/active?page=3", "/active?page=4", "/ended"}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(requests, want) {
		t.Errorf("requests = %q, want %q", requests, want)
	}
	if got := fmt.Sprintf(ActiveURL, 3); got != "https://api.hypixel.net/v2/skyblock/auctions?page=3" {
		t.Errorf("ActiveURL gives %q", got)
	}
}

func TestStringScanMatchesByteByByteScan(t *testing.T) {
	alphabet := []byte{'a', ' ', '"', '\\', 'u', 'n', '0', 0x0a, 0x1f, 0x00, 0x7f, 0xc3, 0xa9}
	r := rand.New(rand.NewPCG(3, 5))
	for range 50_000 {
		data := []byte{'"'}
		for range r.IntN(40) {
			data = append(data, alphabet[r.IntN(len(alphabet))])
		}
		p := jsonParser{data: data}
		end, escaped, err := p.stringEnd()
		slowEnd, slowEscaped, slowErr := p.stringEndSlow(1)
		if end != slowEnd || escaped != slowEscaped || fmt.Sprint(err) != fmt.Sprint(slowErr) {
			t.Fatalf("%q: fast scan gave (%d, %v, %v), byte scan gave (%d, %v, %v)",
				data, end, escaped, err, slowEnd, slowEscaped, slowErr)
		}
	}
}

func TestHasControlMatchesByteCheck(t *testing.T) {
	alphabet := []byte{'a', 0x00, 0x1f, 0x20, 0x21, 0x7f, 0x80, 0x9f, 0xa0, 0xff}
	r := rand.New(rand.NewPCG(7, 9))
	for range 50_000 {
		text := make([]byte, r.IntN(40))
		for i := range text {
			// Mostly plain bytes, so long runs without a control byte occur.
			text[i] = alphabet[r.IntN(len(alphabet))]
			if r.IntN(3) != 0 {
				text[i] = alphabet[5+r.IntN(5)]
			}
		}
		want := slices.ContainsFunc(text, func(b byte) bool { return b < 0x20 })
		if got := hasControl(text); got != want {
			t.Fatalf("hasControl(%x) = %v, want %v", text, got, want)
		}
	}
}

func TestStringsDecodeLikeEncodingJSON(t *testing.T) {
	runes := []rune{'a', '"', '\\', '/', '\n', '\t', '\b', '\f', 0x01, 0x1f, '<', '&', 'é', '§', '😀', 0x2028}
	r := rand.New(rand.NewPCG(11, 13))
	for range 20_000 {
		var text strings.Builder
		for range r.IntN(30) {
			text.WriteRune(runes[r.IntN(len(runes))])
		}
		encoded, err := json.Marshal(text.String())
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseJSON(encoded)
		if err != nil {
			t.Fatalf("parse %s: %v", encoded, err)
		}
		if got != text.String() {
			t.Fatalf("parse %s = %q, want %q", encoded, got, text.String())
		}
	}
	// \x5c is a backslash: these texts hold JSON \u escapes.
	for text, want := range map[string]string{
		"\"\x5c/\x5cb\x5cf\x5cu00e9\"": "/\b\f\xc3\xa9",
		"\"x\x5cud83d\x5cude00y\"":     "x\xf0\x9f\x98\x80y",
		"\"lone \x5cud83d here\"":      "lone \xef\xbf\xbd here",
		"\"\x5cude00\x5cud83d\"":       "\xef\xbf\xbd\xef\xbf\xbd",
		`"tail \\"`:                    `tail \`,
		`"run then \" escape"`:         `run then " escape`,
		`"\"\"\"\"\"\"\"\"\"\""`:       `""""""""""`,
	} {
		if got := mustJSON(t, text); got != want {
			t.Errorf("parse %s = %q, want %q", text, got, want)
		}
	}
	for _, text := range []string{`"a\x"`, `"\u12"`, `"a` + "\x01" + `b"`, `"open`, `"ends in \"`} {
		if _, err := parseJSON([]byte(text)); !errors.Is(err, errJSON) {
			t.Errorf("parse %q err = %v, want a JSON error", text, err)
		}
	}
}

func TestNestedObjectsKeepFirstPositionOfRepeatedKeys(t *testing.T) {
	got := mustJSON(t, `{"a": 1, "b": {"a": 2, "b": [{"a": 3, "a": 4}, {}]}, "c": {}, "a": 5}`)
	want := bson.D{
		{Key: "a", Value: 5},
		{Key: "b", Value: bson.D{
			{Key: "a", Value: 2},
			{Key: "b", Value: bson.A{bson.D{{Key: "a", Value: 4}}, bson.D{}}},
		}},
		{Key: "c", Value: bson.D{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

func TestNewChecksItsDependencies(t *testing.T) {
	ctx := context.Background()
	full := Deps{
		DB:            testDB(t),
		HTTP:          httpx.New("http://127.0.0.1:1", quiet),
		Catalog:       testCatalog(t),
		Players:       &fakePlayers{},
		Ranks:         &fakeRanks{},
		POI:           poiSet{},
		ActiveUploads: &fakeUploads{},
		EndedUploads:  &fakeUploads{},
	}
	cases := []struct {
		name   string
		change func(*Deps)
		want   string
	}{
		{"no database", func(d *Deps) { d.DB = nil }, "auctionhouse: Deps.DB is required"},
		{"no HTTP client", func(d *Deps) { d.HTTP = nil }, "auctionhouse: Deps.HTTP is required"},
		{"no catalog", func(d *Deps) { d.Catalog = nil }, "auctionhouse: Deps.Catalog is required"},
		{"no rank lookup", func(d *Deps) { d.Ranks = nil }, "auctionhouse: Deps.Players, Deps.Ranks, and Deps.POI are required"},
		{"no upload queue", func(d *Deps) { d.EndedUploads = nil }, "auctionhouse: Deps.ActiveUploads and Deps.EndedUploads are required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			deps := full
			c.change(&deps)
			if _, err := New(ctx, deps); err == nil || err.Error() != c.want {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
	tracker, err := New(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if tracker.pageConcurrency != DefaultPageConcurrency || tracker.items.limit != DefaultItemCacheSize {
		t.Errorf("defaults = %d pages, %d items", tracker.pageConcurrency, tracker.items.limit)
	}
}
