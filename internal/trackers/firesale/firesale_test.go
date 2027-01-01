package firesale

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var channels = subscriptions.Channels{{ID: 1, Ping: "<@&100>"}, {ID: 2, Ping: ""}}

func openDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "skypixel.db"), "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func queued(t *testing.T, db *store.DB) []store.PendingAlert {
	t.Helper()
	alerts, err := db.DueAlerts(context.Background(), math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

// testCatalog is the catalog tests/support.py installs.
func testCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "items.json"))
	if err != nil {
		t.Fatal(err)
	}
	items, err := catalog.ValidateItems(data)
	if err != nil {
		t.Fatal(err)
	}
	client := httpx.New("http://127.0.0.1:1", quiet)
	t.Cleanup(client.Close)
	c := catalog.New(client, quiet)
	if err := c.Initialize(items); err != nil {
		t.Fatal(err)
	}
	return c
}

// fakeUploads records what the tracker uploads.
type fakeUploads struct {
	mu      sync.Mutex
	docs    []bson.D
	flushes int
	closes  int
}

func (f *fakeUploads) Append(doc bson.D) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs = append(f.docs, doc)
	return nil
}

func (f *fakeUploads) Flush(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushes++
	return nil
}

func (f *fakeUploads) Close(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	return nil
}

func newTracker(t *testing.T, db *store.DB, subs subscriptions.Channels) (*Tracker, *fakeUploads) {
	t.Helper()
	uploads := &fakeUploads{}
	tracker, err := New(context.Background(), Deps{
		DB:            db,
		Catalog:       testCatalog(t),
		Uploads:       uploads,
		Subscriptions: &subscriptions.Subscriptions{FireSale: subs},
		Logger:        quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tracker, uploads
}

// setSales sets the in-memory state, as the Python tests set
// cog.data.data.
func setSales(t *testing.T, tracker *Tracker, text string) {
	t.Helper()
	data := store.NewMap[json.RawMessage](0)
	if err := data.UnmarshalJSON([]byte(text)); err != nil {
		t.Fatal(err)
	}
	tracker.state.ResetLocal(data)
}

func salesOf(t *testing.T, text string) *store.Map[Sale] {
	t.Helper()
	ordered := store.NewMap[json.RawMessage](0)
	if err := ordered.UnmarshalJSON([]byte(text)); err != nil {
		t.Fatal(err)
	}
	sales := store.NewMap[Sale](ordered.Len())
	for id, value := range ordered.All() {
		sale := store.NewMap[json.RawMessage](0)
		if err := sale.UnmarshalJSON(value); err != nil {
			t.Fatal(err)
		}
		sales.Set(id, sale)
	}
	return sales
}

func returning(t *testing.T, texts ...string) func(context.Context) (*store.Map[Sale], error) {
	return func(context.Context) (*store.Map[Sale], error) {
		text := texts[0]
		if len(texts) > 1 {
			texts = texts[1:]
		}
		return salesOf(t, text), nil
	}
}

func failSaves(db *store.DB, errs ...error) {
	var mu sync.Mutex
	db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point != store.PointSave {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		if len(errs) == 0 {
			return nil
		}
		err := errs[0]
		errs = errs[1:]
		return err
	})
}

func stateText(t *testing.T, tracker *Tracker) string {
	t.Helper()
	encoded, err := tracker.state.Data().MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

const fullSale = `{"amount": 1, "price": 1, "start": 1000, "end": 1000000000000000}`

// test_trackers.py: test_failed_fire_sale_save_keeps_the_sale_for_retry
func TestFailedFireSaleSaveKeepsTheSaleForRetry(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db, subscriptions.Channels{{ID: 1, Ping: "ping"}})
	setSales(t, tracker, `{"OLD": {"amount": 1}}`)
	tracker.fetch = returning(t, `{"NEW": `+fullSale+`}`)
	failure := errors.New("disk")
	failSaves(db, failure)
	if _, err := tracker.Poll(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	if tracker.state.Has("NEW") || len(queued(t, db)) != 0 {
		t.Fatal("a failed save kept the sale or its alert")
	}
	for range 2 {
		if _, err := tracker.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if !tracker.state.Has("NEW") || len(queued(t, db)) != 1 {
		t.Fatalf("NEW saved = %v, queued = %d", tracker.state.Has("NEW"), len(queued(t, db)))
	}
}

// test_trackers.py: test_fire_sale_alert_build_failure_keeps_the_sale_for_retry.
// Python patched send to fail once; here the first answer has a sale the
// embed cannot be built from, and the second fixes it.
func TestFireSaleAlertBuildFailureKeepsTheSaleForRetry(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db, channels)
	setSales(t, tracker, `{"OLD": {"amount": 1}}`)
	tracker.fetch = returning(t, `{"NEW": {"amount": 2}}`, `{"NEW": {"amount": 2, "price": 1, "start": 0, "end": 1}}`)
	var keyErr *KeyError
	if _, err := tracker.Poll(context.Background()); !errors.As(err, &keyErr) || keyErr.Key != "price" {
		t.Fatalf("err = %v", err)
	}
	if tracker.state.Has("NEW") {
		t.Fatal("a failed alert kept the sale")
	}
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if raw, _ := tracker.state.Get("NEW"); string(raw) != `{"amount":2,"price":1,"start":0,"end":1}` {
		t.Fatalf("NEW = %s", raw)
	}
}

// test_trackers.py: test_first_fire_sale_poll_saves_without_notifications
func TestFirstFireSalePollSavesWithoutNotifications(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db, channels)
	if tracker.initialized {
		t.Fatal("a tracker without saved state is initialized")
	}
	saves := 0
	db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointSave {
			saves++
		}
		return nil
	})
	tracker.fetch = returning(t, `{"ONE": {"amount": 1}, "TWO": {"amount": 2}}`)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if saves != 1 || len(queued(t, db)) != 0 {
		t.Fatalf("saves = %d, queued = %d", saves, len(queued(t, db)))
	}
	if got := stateText(t, tracker); got != `{"ONE":{"amount":1},"TWO":{"amount":2}}` {
		t.Fatalf("state = %s", got)
	}
}

// test_trackers.py: test_ended_fire_sales_are_forgotten_and_can_repeat
func TestEndedFireSalesAreForgottenAndCanRepeat(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db, channels)
	tracker.now = func() time.Time { return time.UnixMilli(5_000) }
	setSales(t, tracker, `{"OLD": {"end": 1000}, "LIVE": {"end": 1000000000000000}}`)
	tracker.fetch = returning(t, `{}`)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if keys := tracker.state.Data().Keys(); !slices.Equal(keys, []string{"LIVE"}) {
		t.Fatalf("keys = %v", keys)
	}
	setSales(t, tracker, `{}`)
	tracker.fetch = returning(t, `{"OLD": `+fullSale+`}`)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, db)) != len(channels) {
		t.Fatalf("queued %d alerts, want one per channel", len(queued(t, db)))
	}
}

func TestSalesWithoutANumericEndAreKept(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db, channels)
	tracker.now = func() time.Time { return time.UnixMilli(5_000) }
	setSales(t, tracker, `{"A": {}, "B": {"end": "soon"}, "C": {"end": 4999.5}, "D": {"end": 5001}}`)
	tracker.fetch = returning(t, `{}`)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if keys := tracker.state.Data().Keys(); !slices.Equal(keys, []string{"A", "B", "D"}) {
		t.Fatalf("keys = %v", keys)
	}
}

// test_tracker_validation.py: test_empty_first_poll_is_saved_and_a_later_sale_is_announced
func TestEmptyFirstPollIsSavedAndALaterSaleIsAnnounced(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db, channels)
	tracker.fetch = returning(t, `{}`, `{"NEW": {"amount": 1, "price": 1, "start": 1000, "end": 2000}}`)
	tracker.now = func() time.Time { return time.UnixMilli(0) }
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !tracker.initialized {
		t.Fatal("the empty first poll did not initialize the tracker")
	}
	raw, ok, err := db.LoadState(context.Background(), StateName)
	if err != nil || !ok || string(raw) != `{}` {
		t.Fatalf("saved %s %v %v", raw, ok, err)
	}
	restarted, _ := newTracker(t, db, channels)
	if !restarted.initialized {
		t.Fatal("saved empty state is not initialized after a restart")
	}
	if len(queued(t, db)) != 0 {
		t.Fatal("the empty first poll queued alerts")
	}
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	alerts := queued(t, db)
	if len(alerts) != len(channels) {
		t.Fatalf("queued %d alerts", len(alerts))
	}
	var embed struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(alerts[0].Embeds[0], &embed); err != nil || embed.Title != "New Fire Sale Added!" {
		t.Fatalf("title = %q, %v", embed.Title, err)
	}
	if !tracker.state.Has("NEW") {
		t.Fatal("NEW was not saved")
	}
}

// test_tracker_validation.py: test_failed_empty_first_save_keeps_initialization_pending
func TestFailedEmptyFirstSaveKeepsInitializationPending(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db, channels)
	tracker.fetch = returning(t, `{}`)
	failure := errors.New("disk")
	failSaves(db, failure)
	if _, err := tracker.Poll(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	if tracker.initialized {
		t.Fatal("a failed save initialized the tracker")
	}
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !tracker.initialized {
		t.Fatal("the retried save did not initialize the tracker")
	}
}

func TestUnchangedSalesAreNotSaved(t *testing.T) {
	db := openDB(t)
	tracker, uploads := newTracker(t, db, channels)
	tracker.fetch = returning(t, `{"A": `+fullSale+`}`)
	for range 3 {
		if _, err := tracker.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	saves := 0
	db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointSave {
			saves++
		}
		return nil
	})
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if saves != 0 {
		t.Fatal("an unchanged poll saved the state")
	}
	// Every poll uploads every sale and flushes the queue.
	if len(uploads.docs) != 4 || uploads.flushes != 4 {
		t.Fatalf("docs = %d, flushes = %d", len(uploads.docs), uploads.flushes)
	}
}

func TestUploadedDocuments(t *testing.T) {
	db := openDB(t)
	tracker, uploads := newTracker(t, db, channels)
	tracker.fetch = returning(t, `{"A": {"amount": 3000000000, "price": 5, "start": 1.5, "end": 2, "nested": {"z": [true, null, "x"]}}}`)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := bson.D{
		{Key: "amount", Value: int64(3000000000)},
		{Key: "price", Value: int32(5)},
		{Key: "start", Value: 1.5},
		{Key: "end", Value: int32(2)},
		{Key: "nested", Value: bson.D{{Key: "z", Value: bson.A{true, nil, "x"}}}},
		{Key: "_id", Value: "A"},
	}
	if len(uploads.docs) != 1 || !reflect.DeepEqual(uploads.docs[0], want) {
		t.Fatalf("docs = %#v", uploads.docs)
	}
	if err := tracker.Close(context.Background()); err != nil || uploads.closes != 1 {
		t.Fatalf("close: %v, closes = %d", err, uploads.closes)
	}
}

func TestParseFireSales(t *testing.T) {
	sales, err := ParseFireSales([]byte(`{"success": true, "sales": [
		{"item_id": "B", "amount": 1, "item_id": "A", "price": 2},
		{"price": 1, "item_id": "C"},
		{"item_id": "A", "amount": 9}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if keys := sales.Keys(); !slices.Equal(keys, []string{"A", "C"}) {
		t.Fatalf("keys = %v", keys)
	}
	a, _ := sales.Get("A")
	if encoded, _ := a.MarshalJSON(); string(encoded) != `{"amount":9}` {
		t.Fatalf("A = %s", encoded)
	}
	c, _ := sales.Get("C")
	if encoded, _ := c.MarshalJSON(); string(encoded) != `{"price":1}` {
		t.Fatalf("C = %s", encoded)
	}
	tests := map[string]string{
		`[]`:                               "The fire sale API did not return a sales list.",
		`{"sales": null}`:                  "The fire sale API did not return a sales list.",
		`{"sales": [1]}`:                   "The fire sale API did not return a sales list.",
		`{"sales": [{"item_id": 5}]}`:      "A fire sale has no item id.",
		`{"sales": [{"amount": 5}]}`:       "'item_id'",
		`{"sales": [{"item_id": "A"}, 1]}`: "The fire sale API did not return a sales list.",
	}
	for body, want := range tests {
		if _, err := ParseFireSales([]byte(body)); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %s", body, err, want)
		}
	}
}

func TestGetFireSales(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"success": true, "sales": [{"item_id": "A", "amount": 1}]}`)
	}))
	defer server.Close()
	client := httpx.New(server.URL, quiet)
	defer client.Close()
	sales, err := GetFireSales(context.Background(), client, server.URL)
	if err != nil || !sales.Has("A") {
		t.Fatalf("sales = %v, err = %v", sales, err)
	}
}

func TestSaleNumberChecks(t *testing.T) {
	sale := store.NewMap[json.RawMessage](0)
	for key, value := range map[string]string{"amount": `"5"`, "price": `1`, "start": `1`, "end": `1`} {
		sale.Set(key, json.RawMessage(value))
	}
	_, err := FireSaleEmbed(nil, "A", sale)
	if err == nil || err.Error() != "The fire sale amount is not a number." {
		t.Fatalf("err = %v", err)
	}
}

type goldenCase struct {
	Name  string `json:"name"`
	Sales []struct {
		ItemID string          `json:"item_id"`
		Sale   json.RawMessage `json:"sale"`
	} `json:"sales"`
	Alerts []goldenAlert `json:"alerts"`
}

type goldenAlert struct {
	ChannelID int64           `json:"channel_id"`
	ThreadID  *int64          `json:"thread_id"`
	Payload   json.RawMessage `json:"payload"`
}

// TestGolden compares the alerts with the ones the Python tracker builds,
// from testdata/gen_golden.py.
func TestGolden(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	tracker := &Tracker{catalog: testCatalog(t), subs: &subscriptions.Subscriptions{FireSale: channels}, logger: quiet}
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			var embedList []*discordgo.MessageEmbed
			for _, entry := range test.Sales {
				sale := store.NewMap[json.RawMessage](0)
				if err := sale.UnmarshalJSON(entry.Sale); err != nil {
					t.Fatal(err)
				}
				embed, err := tracker.FireSaleEmbed(entry.ItemID, sale)
				if err != nil {
					t.Fatal(err)
				}
				embedList = append(embedList, embed)
			}
			checkAlerts(t, tracker.send(embedList), test.Alerts)
		})
	}
}

// skyCryptImage matches the item image URLs Python used. Go uses the
// RagingEnbyAPI item render instead.
var skyCryptImage = regexp.MustCompile(`https://sky\.shiiyu\.moe/api/item/([^"]*)`)

func checkAlerts(t *testing.T, got []store.Alert, want []goldenAlert) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d alerts, want %d", len(got), len(want))
	}
	for i, alert := range got {
		if alert.ChannelID != want[i].ChannelID || want[i].ThreadID != nil || alert.ThreadID != 0 {
			t.Errorf("alert %d goes to %d/%d, want %d/%v", i, alert.ChannelID, alert.ThreadID, want[i].ChannelID, want[i].ThreadID)
		}
		payload, err := alert.Payload()
		if err != nil {
			t.Fatal(err)
		}
		wantPayload := skyCryptImage.ReplaceAll(want[i].Payload, []byte("https://api.ragingenby.dev/render/skyblock/$1.webp"))
		if g, w := normalize(t, payload), normalize(t, wantPayload); !reflect.DeepEqual(g, w) {
			t.Errorf("alert %d:\n got %s\nwant %s", i, payload, wantPayload)
		}
	}
}

// normalize decodes a payload and replaces the random credit footer with a
// placeholder.
func normalize(t *testing.T, payload []byte) any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(payload, &value); err != nil {
		t.Fatal(err)
	}
	embedList, _ := value["embeds"].([]any)
	for _, item := range embedList {
		embed := item.(map[string]any)
		if footer, ok := embed["footer"].(map[string]any); ok {
			text, _ := footer["text"].(string)
			if !slices.Contains(constants.CreditFooters[:], text) {
				t.Errorf("footer %q is not a credit footer", text)
			}
			footer["text"] = "<credit>"
		}
	}
	return value
}
