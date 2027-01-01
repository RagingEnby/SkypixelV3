package zone

import (
	"bytes"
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
	"slices"
	"strings"
	"testing"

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

func newTracker(t *testing.T, db *store.DB, logger *slog.Logger) *Tracker {
	t.Helper()
	client := httpx.New("http://127.0.0.1:1", quiet)
	t.Cleanup(client.Close)
	tracker, err := New(context.Background(), Deps{
		DB:            db,
		HTTP:          client,
		Subscriptions: &subscriptions.Subscriptions{Zone: channels},
		Logger:        logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tracker
}

func TestGetZones(t *testing.T) {
	tests := []struct {
		body string
		want []string
	}{
		{`{"zones": ["b", "a", "b"]}`, []string{"b", "a"}},
		{`{"zones": []}`, []string{}},
		{`{"zones": ["a", 1]}`, nil},
		// A null entry is not text. Found in the phase 3 review.
		{`{"zones": ["a", null]}`, nil},
		{`{"zones": null}`, nil},
		{`{}`, nil},
		{`["a"]`, nil},
	}
	for _, test := range tests {
		var path string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			_, _ = io.WriteString(w, test.body)
		}))
		client := httpx.New(server.URL, quiet)
		zones, err := GetZones(context.Background(), client, client.APIURL()+Path)
		server.Close()
		client.Close()
		if path != "/hypixel/skyblock/zones" {
			t.Errorf("requested %s", path)
		}
		if test.want != nil {
			if err != nil || !slices.Equal(zones, test.want) {
				t.Errorf("%s: got %v, %v", test.body, zones, err)
			}
			continue
		}
		var responseErr *ResponseError
		if !errors.As(err, &responseErr) || err.Error() != "The zone API did not return a zones list." {
			t.Errorf("%s: err = %v", test.body, err)
		}
	}
}

func TestNewSetsAnEmptyList(t *testing.T) {
	var logs bytes.Buffer
	tracker := newTracker(t, openDB(t), slog.New(slog.NewTextHandler(&logs, nil)))
	if !strings.Contains(logs.String(), "The saved zone list is empty.") {
		t.Fatalf("logs = %s", logs.String())
	}
	if raw, _ := tracker.state.Get(StateName); string(raw) != "[]" {
		t.Fatalf("zones = %s", raw)
	}
}

func TestPollSavesNewZonesAndAnnouncesThemOnceZonesAreSaved(t *testing.T) {
	db := openDB(t)
	tracker := newTracker(t, db, quiet)
	tracker.fetch = func(context.Context) ([]string, error) { return []string{"hub", "dwarven_mines"}, nil }
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, db)) != 0 {
		t.Fatal("the first zones were announced")
	}
	raw, _, _ := db.LoadState(context.Background(), StateName)
	if string(raw) != `{"zones":["dwarven_mines","hub"]}` {
		t.Fatalf("saved %s", raw)
	}
	tracker.fetch = func(context.Context) ([]string, error) {
		return []string{"hub", "zeta", "galatea", "dwarven_mines"}, nil
	}
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, _, _ = db.LoadState(context.Background(), StateName)
	if string(raw) != `{"zones":["dwarven_mines","hub","galatea","zeta"]}` {
		t.Fatalf("saved %s", raw)
	}
	alerts := queued(t, db)
	if len(alerts) != len(channels) {
		t.Fatalf("queued %d alerts", len(alerts))
	}
	var embed struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(alerts[0].Embeds[0], &embed); err != nil {
		t.Fatal(err)
	}
	if want := "New areas/zones have been added to SkyBlock's API.\n```\ngalatea\nzeta\n```"; embed.Description != want {
		t.Fatalf("description = %q", embed.Description)
	}
	// Known zones change nothing.
	db.SetWriteHook(func(store.WritePoint, string) error { return errors.New("unexpected save") })
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type goldenCase struct {
	Name   string        `json:"name"`
	Zones  []string      `json:"zones"`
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
	tracker := &Tracker{subs: &subscriptions.Subscriptions{Zone: channels}, logger: quiet}
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			checkAlerts(t, tracker.onNewZone(test.Zones), test.Alerts)
		})
	}
}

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
		if g, w := normalize(t, payload), normalize(t, want[i].Payload); !reflect.DeepEqual(g, w) {
			t.Errorf("alert %d:\n got %s\nwant %s", i, payload, want[i].Payload)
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
