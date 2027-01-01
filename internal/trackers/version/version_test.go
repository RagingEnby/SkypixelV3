package version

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
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/outbox"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var channels = subscriptions.Channels{{ID: 1, Ping: "<@&100>"}, {ID: 2, Ping: ""}}

func openDB(t *testing.T, path string) *store.DB {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "skypixel.db")
	}
	db, err := store.Open(context.Background(), path, "", quiet)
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

func newTracker(t *testing.T, db *store.DB, subs subscriptions.Channels, logger *slog.Logger) *Tracker {
	t.Helper()
	tracker, err := New(context.Background(), Deps{
		DB:            db,
		Subscriptions: &subscriptions.Subscriptions{Version: subs},
		Logger:        logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tracker
}

// withVersion sets the in-memory version, as the Python tests set
// cog.data.data.
func withVersion(tracker *Tracker, version string) {
	data := store.NewMap[json.RawMessage](1)
	encoded, _ := json.Marshal(version)
	data.Set(StateName, encoded)
	tracker.state.ResetLocal(data)
}

func returning(versions ...string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		version := versions[0]
		if len(versions) > 1 {
			versions = versions[1:]
		}
		return version, nil
	}
}

func failSaves(db *store.DB, err error) {
	db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointSave {
			return err
		}
		return nil
	})
}

func TestGetVersion(t *testing.T) {
	tests := []struct {
		body string
		want string
	}{
		{`{"success": true, "version": "0.23.1", "skills": {}}`, "0.23.1"},
		{`{"version": ""}`, ""},
		{`{"version": 5}`, ""},
		{`{"version": null}`, ""},
		{`{}`, ""},
		{`["0.23.1"]`, ""},
		{`null`, ""},
	}
	for _, test := range tests {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, test.body)
		}))
		client := httpx.New(server.URL, quiet)
		version, err := GetVersion(context.Background(), client, server.URL, quiet)
		server.Close()
		client.Close()
		if test.want != "" {
			if err != nil || version != test.want {
				t.Errorf("%s: got %q, %v", test.body, version, err)
			}
			continue
		}
		var responseErr *ResponseError
		if !errors.As(err, &responseErr) || err.Error() != "The skills API did not return a version." {
			t.Errorf("%s: err = %v", test.body, err)
		}
	}
}

func TestGetVersionReportsHTTPErrors(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	client := httpx.New(server.URL, quiet)
	defer client.Close()
	if _, err := GetVersion(context.Background(), client, server.URL, quiet); !httpx.IsStatus(err, http.StatusNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestNewWarnsWhenNoVersionIsSaved(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	newTracker(t, openDB(t, ""), channels, logger)
	if !strings.Contains(logs.String(), "The saved SkyBlock version is empty.") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestPollSavesTheFirstVersionWithoutAlerts(t *testing.T) {
	db := openDB(t, "")
	tracker := newTracker(t, db, channels, quiet)
	tracker.fetch = returning("0.23.1")
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, db)) != 0 {
		t.Fatal("the first version sent alerts")
	}
	raw, ok, err := db.LoadState(context.Background(), StateName)
	if err != nil || !ok || string(raw) != `{"version":"0.23.1"}` {
		t.Fatalf("saved %s %v %v", raw, ok, err)
	}
}

func TestPollKeepsOtherKeys(t *testing.T) {
	db := openDB(t, "")
	if err := db.Commit(context.Background(), StateName, json.RawMessage(`{"other":1,"version":"a"}`), nil); err != nil {
		t.Fatal(err)
	}
	tracker := newTracker(t, db, channels, quiet)
	tracker.fetch = returning("b")
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, _, _ := db.LoadState(context.Background(), StateName)
	if string(raw) != `{"other":1,"version":"b"}` {
		t.Fatalf("saved %s", raw)
	}
	if len(queued(t, db)) != len(channels) {
		t.Fatal("the change was not announced")
	}
}

// fakeSender records sends. fail makes a send fail as delivery does: a nil
// message with a nil error.
type fakeSender struct {
	mu    sync.Mutex
	fail  bool
	sends []delivery.SendOptions
}

func (f *fakeSender) Muted() bool { return false }

func (f *fakeSender) SendToChannel(_ context.Context, channelID int64, opts delivery.SendOptions) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, opts)
	if f.fail {
		return nil, nil
	}
	return &discordgo.Message{ID: "1", ChannelID: "1"}, nil
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sends)
}

var single = subscriptions.Channels{{ID: 1, Ping: "ping"}}

// test_notifications.py: test_alert_saved_with_state_survives_a_restart_and_is_sent
func TestAlertSavedWithStateSurvivesARestartAndIsSent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skypixel.db")
	db := openDB(t, path)
	tracker := newTracker(t, db, single, quiet)
	withVersion(tracker, "old")
	tracker.fetch = returning("new")
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openDB(t, path)
	if version, _ := newTracker(t, db, single, quiet).saved(); version != "new" {
		t.Fatalf("restarted version = %q", version)
	}
	sender := &fakeSender{}
	if err := outbox.New(db, sender, quiet).Flush(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if sender.count() != 1 || sender.sends[0].Content != "ping" || sender.sends[0].Embeds[0].Description != "`old` ➡ `new`" {
		t.Fatalf("sends = %+v", sender.sends)
	}
	if len(queued(t, db)) != 0 {
		t.Fatal("the sent alert is still queued")
	}
}

// test_notifications.py: test_state_save_failure_does_not_send_alerts
func TestStateSaveFailureDoesNotSendAlerts(t *testing.T) {
	db := openDB(t, "")
	tracker := newTracker(t, db, single, quiet)
	withVersion(tracker, "old")
	tracker.fetch = returning("new")
	failure := errors.New("disk")
	failSaves(db, failure)
	if _, err := tracker.Poll(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	if version, _ := tracker.saved(); version != "old" {
		t.Fatalf("version = %q", version)
	}
	sender := &fakeSender{}
	if err := outbox.New(db, sender, quiet).Flush(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if sender.count() != 0 || len(queued(t, db)) != 0 {
		t.Fatal("a failed save queued or sent alerts")
	}
}

// test_notifications.py: test_each_saved_change_sends_its_own_alert
func TestEachSavedChangeSendsItsOwnAlert(t *testing.T) {
	db := openDB(t, "")
	tracker := newTracker(t, db, single, quiet)
	withVersion(tracker, "old")
	tracker.fetch = returning("new", "new", "old", "new")
	sender := &fakeSender{}
	box := outbox.New(db, sender, quiet)
	for range 4 {
		if _, err := tracker.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := box.Flush(context.Background(), true); err != nil {
			t.Fatal(err)
		}
	}
	if sender.count() != 3 {
		t.Fatalf("sent %d alerts, want 3", sender.count())
	}
	if version, _ := tracker.saved(); version != "new" {
		t.Fatalf("version = %q", version)
	}
}

// test_notifications.py: test_failed_send_keeps_the_alert_after_tracker_state_changes
func TestFailedSendKeepsTheAlertAfterTrackerStateChanges(t *testing.T) {
	db := openDB(t, "")
	tracker := newTracker(t, db, single, quiet)
	withVersion(tracker, "old")
	tracker.fetch = returning("new")
	sender := &fakeSender{fail: true}
	box := outbox.New(db, sender, quiet)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := box.Flush(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if version, _ := tracker.saved(); version != "new" {
		t.Fatalf("version = %q", version)
	}
	if sender.count() != 1 || len(queued(t, db)) != 1 {
		t.Fatalf("sends = %d, queued = %d", sender.count(), len(queued(t, db)))
	}
	sender.mu.Lock()
	sender.fail = false
	sender.mu.Unlock()
	if err := box.Flush(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if sender.count() != 2 || len(queued(t, db)) != 0 {
		t.Fatalf("sends = %d, queued = %d", sender.count(), len(queued(t, db)))
	}
}

type goldenCase struct {
	Name   string        `json:"name"`
	Before string        `json:"before"`
	After  string        `json:"after"`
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
	tracker := &Tracker{subs: &subscriptions.Subscriptions{Version: channels}, logger: quiet}
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			checkAlerts(t, tracker.onVersionChange(test.Before, test.After), test.Alerts)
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
// placeholder. disnake writes "inline": false and discordgo leaves it out,
// which Discord reads the same way.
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
		fields, _ := embed["fields"].([]any)
		for _, field := range fields {
			if entry := field.(map[string]any); entry["inline"] == false {
				delete(entry, "inline")
			}
		}
	}
	return value
}
