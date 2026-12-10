package motd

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
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/minecraft"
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

type fakeStatus struct {
	description string
	err         error
	calls       int
}

func (f *fakeStatus) GetStatus(_ context.Context, host string) (*minecraft.Status, error) {
	f.calls++
	if host != Host {
		return nil, errors.New("wrong host " + host)
	}
	if f.err != nil {
		return nil, f.err
	}
	return &minecraft.Status{MOTD: minecraft.MOTD{Parsed: []minecraft.Component{{Kind: minecraft.ComponentText, Value: f.description}}}}, nil
}

// fallbackServer serves the status API. status 0 answers 200 with body.
type fallbackServer struct {
	*httptest.Server
	client   *httpx.Client
	requests int
}

func newFallback(t *testing.T, status int, body string) *fallbackServer {
	t.Helper()
	f := &fallbackServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.requests++
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, body)
	}))
	f.client = httpx.New("http://127.0.0.1:1", quiet)
	t.Cleanup(func() {
		f.Close()
		f.client.Close()
	})
	return f
}

var lookupFailure = &minecraft.LookupError{Host: Host, Err: errors.New("server did not respond with any information")}

func TestGetMOTDStripsTheLines(t *testing.T) {
	fallback := newFallback(t, 0, `{}`)
	motd, err := GetMOTD(context.Background(), &fakeStatus{description: "  Line 1  \n  Line 2  "}, fallback.client, fallback.URL, quiet)
	if err != nil || !slices.Equal(motd, []string{"Line 1", "Line 2"}) {
		t.Fatalf("got %q, %v", motd, err)
	}
	if fallback.requests != 0 {
		t.Fatal("a working ping used the fallback")
	}
}

// test_trackers.py: test_motd_lookup_falls_back_to_mcstatus_api_when_direct_fails
func TestGetMOTDFallsBackToTheStatusAPI(t *testing.T) {
	var logs bytes.Buffer
	fallback := newFallback(t, 0, `{"online": true, "motd": {"raw": "  Line 1  \n  Line 2  "}}`)
	motd, err := GetMOTD(context.Background(), &fakeStatus{err: lookupFailure}, fallback.client, fallback.URL,
		slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil || !slices.Equal(motd, []string{"Line 1", "Line 2"}) {
		t.Fatalf("got %q, %v", motd, err)
	}
	if fallback.requests != 1 || !strings.Contains(logs.String(), "Direct Hypixel MOTD lookup failed; using api.mcstatus.io fallback.") {
		t.Fatalf("requests = %d, logs = %s", fallback.requests, logs.String())
	}
}

// test_trackers.py: test_motd_lookup_raises_after_exhausting_retries. The
// retries are tested in internal/minecraft.
func TestGetMOTDReturnsTheLookupErrorWhenTheServerIsOffline(t *testing.T) {
	for _, body := range []string{
		`{"online": false}`,
		`{"online": "true", "motd": {"raw": "x"}}`,
		`{"online": true}`,
		`{"online": true, "motd": "x"}`,
		`{"online": true, "motd": {"raw": ""}}`,
		`{"online": true, "motd": {"raw": 5}}`,
		`[]`,
	} {
		fallback := newFallback(t, 0, body)
		_, err := GetMOTD(context.Background(), &fakeStatus{err: lookupFailure}, fallback.client, fallback.URL, quiet)
		if !errors.Is(err, lookupFailure) || fallback.requests != 1 {
			t.Errorf("%s: err = %v, requests = %d", body, err, fallback.requests)
		}
	}
}

// test_trackers.py: test_motd_lookup_raises_direct_error_when_fallback_request_fails
func TestGetMOTDReturnsTheLookupErrorWhenTheFallbackFails(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
	}{{http.StatusNotFound, `{}`}, {0, `not json`}} {
		var logs bytes.Buffer
		fallback := newFallback(t, test.status, test.body)
		_, err := GetMOTD(context.Background(), &fakeStatus{err: lookupFailure}, fallback.client, fallback.URL,
			slog.New(slog.NewTextHandler(&logs, nil)))
		if !errors.Is(err, lookupFailure) || fallback.requests != 1 {
			t.Errorf("%d %s: err = %v, requests = %d", test.status, test.body, err, fallback.requests)
		}
		if !strings.Contains(logs.String(), "Hypixel MOTD fallback lookup via api.mcstatus.io failed.") {
			t.Errorf("logs = %s", logs.String())
		}
	}
}

func TestGetMOTDDoesNotFallBackForMalformedStatus(t *testing.T) {
	fallback := newFallback(t, 0, `{"online": true, "motd": {"raw": "x"}}`)
	malformed := &minecraft.MalformedStatusError{Message: "bad description"}
	_, err := GetMOTD(context.Background(), &fakeStatus{err: malformed}, fallback.client, fallback.URL, quiet)
	if !errors.Is(err, malformed) || fallback.requests != 0 {
		t.Fatalf("err = %v, requests = %d", err, fallback.requests)
	}
}

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func newTracker(t *testing.T, db *store.DB) (*Tracker, *clock) {
	t.Helper()
	tracker, err := New(context.Background(), Deps{
		DB:            db,
		Subscriptions: &subscriptions.Subscriptions{Motd: channels},
		Logger:        quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	tracker.now = c.Now
	return tracker, c
}

func pollMOTD(t *testing.T, tracker *Tracker, lines ...string) error {
	t.Helper()
	tracker.fetch = func(context.Context) ([]string, error) { return lines, nil }
	_, err := tracker.Poll(context.Background())
	return err
}

func contents(t *testing.T, db *store.DB) []string {
	t.Helper()
	var result []string
	for _, alert := range queued(t, db) {
		if alert.ChannelID == 1 {
			text := "<nil>"
			if alert.Content != nil {
				text = *alert.Content
			}
			result = append(result, text)
		}
	}
	return result
}

func TestPollPingsAtMostOnceEveryTenMinutes(t *testing.T) {
	db := openDB(t)
	tracker, c := newTracker(t, db)
	if err := pollMOTD(t, tracker, "one"); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, db)) != 0 {
		t.Fatal("the first MOTD was announced")
	}
	steps := []struct {
		after time.Duration
		motd  string
	}{
		{0, "two"},
		{5 * time.Minute, "three"},
		{5 * time.Minute, "four"},
		{time.Second, "five"},
		{0, "five"},
	}
	for _, step := range steps {
		c.now = c.now.Add(step.after)
		if err := pollMOTD(t, tracker, step.motd); err != nil {
			t.Fatal(err)
		}
	}
	// Ten minutes after the ping is not more than ten minutes, so "four"
	// goes without one. "five" comes a second later.
	want := []string{"<@&100>", "", "", "<@&100>"}
	if got := contents(t, db); !slices.Equal(got, want) {
		t.Fatalf("contents = %q, want %q", got, want)
	}
	raw, _, _ := db.LoadState(context.Background(), StateName)
	if string(raw) != `{"motd":["five"]}` {
		t.Fatalf("saved %s", raw)
	}
}

func TestFailedSaveDoesNotStartThePingCooldown(t *testing.T) {
	db := openDB(t)
	tracker, _ := newTracker(t, db)
	if err := pollMOTD(t, tracker, "one"); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("disk")
	db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointSave {
			return failure
		}
		return nil
	})
	if err := pollMOTD(t, tracker, "two"); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	db.SetWriteHook(nil)
	if err := pollMOTD(t, tracker, "two"); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, db); !slices.Equal(got, []string{"<@&100>"}) {
		t.Fatalf("contents = %q", got)
	}
}

func TestEmptySavedMOTDIsNotAnnounced(t *testing.T) {
	db := openDB(t)
	if err := db.Commit(context.Background(), StateName, json.RawMessage(`{"motd":[]}`), nil); err != nil {
		t.Fatal(err)
	}
	tracker, _ := newTracker(t, db)
	if err := pollMOTD(t, tracker, "one"); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, db)) != 0 {
		t.Fatal("a change from an empty MOTD was announced")
	}
}

func TestReprList(t *testing.T) {
	if got := reprList([]string{"a", "it's", "§a"}); got != `['a', "it's", '§a']` {
		t.Fatalf("reprList = %s", got)
	}
}

type goldenCase struct {
	Name   string        `json:"name"`
	Ping   bool          `json:"ping"`
	Before []string      `json:"before"`
	After  []string      `json:"after"`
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
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			tracker := &Tracker{subs: &subscriptions.Subscriptions{Motd: channels}, logger: quiet, now: time.Now}
			if !test.Ping {
				tracker.lastPing = time.Now()
			}
			checkAlerts(t, tracker.onMOTDUpdate(test.Before, test.After), test.Alerts)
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
