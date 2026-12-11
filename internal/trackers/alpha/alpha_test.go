package alpha

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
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

// countSaves counts the tracker's state saves.
func countSaves(db *store.DB) *int {
	saves := new(int)
	db.SetWriteHook(func(point store.WritePoint, tracker string) error {
		if point == store.PointSave && tracker == StateName {
			*saves++
		}
		return nil
	})
	return saves
}

func newTracker(t *testing.T, db *store.DB) *Tracker {
	t.Helper()
	tracker, err := New(context.Background(), Deps{
		DB:            db,
		Subscriptions: &subscriptions.Subscriptions{Alpha: channels},
		Logger:        quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tracker
}

func mapOf(t *testing.T, text string) *store.Map[json.RawMessage] {
	t.Helper()
	data := store.NewMap[json.RawMessage](0)
	if err := data.UnmarshalJSON([]byte(text)); err != nil {
		t.Fatal(err)
	}
	return data
}

type fakeStatus struct {
	raw   string
	err   error
	hosts []string
}

func (f *fakeStatus) GetStatus(_ context.Context, host string) (*minecraft.Status, error) {
	f.hosts = append(f.hosts, host)
	if f.err != nil {
		return nil, f.err
	}
	return &minecraft.Status{Raw: json.RawMessage(f.raw)}, nil
}

// test_contract.py: test_alpha_status_format
func TestFlattenStatus(t *testing.T) {
	flat, err := FlattenStatus(json.RawMessage(`{"version": {"name": "1.8", "protocol": 47}, "players": {"max": 100}, "description": "Alpha"}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := flat.MarshalJSON()
	if want := `{"MC Version":"1.8","Version Protocol":47,"Max Players":100,"MOTD":"Alpha"}`; string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFlattenStatusKeepsTheRawValues(t *testing.T) {
	flat, err := FlattenStatus(json.RawMessage(`{"version":{"name":"1.21","protocol":767},"players":{"max":500,"online":3},"description":{"text":"Alpha","extra":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	motd, _ := flat.Get(KeyMOTD)
	if string(motd) != `{"text":"Alpha","extra":[]}` {
		t.Fatalf("MOTD = %s", motd)
	}
}

func TestFlattenStatusMissingFields(t *testing.T) {
	tests := []struct{ raw, key string }{
		{`{"players": {"max": 1}, "description": ""}`, "version"},
		{`{"version": "1.8", "players": {"max": 1}, "description": ""}`, "version"},
		{`{"version": {"protocol": 47}, "players": {"max": 1}, "description": ""}`, "name"},
		{`{"version": {"name": "1.8"}, "players": {"max": 1}, "description": ""}`, "protocol"},
		{`{"version": {"name": "1.8", "protocol": 47}, "description": ""}`, "players"},
		{`{"version": {"name": "1.8", "protocol": 47}, "players": {}, "description": ""}`, "max"},
		{`{"version": {"name": "1.8", "protocol": 47}, "players": {"max": 1}}`, "description"},
	}
	for _, test := range tests {
		_, err := FlattenStatus(json.RawMessage(test.raw))
		var fieldErr *FieldError
		if !errors.As(err, &fieldErr) || fieldErr.Key != test.key {
			t.Errorf("%s: got %v, want a missing %q", test.raw, err, test.key)
		}
	}
	if (&FieldError{Key: "version"}).Error() != "'version'" {
		t.Error("FieldError does not print like a KeyError")
	}
}

// test_trackers.py: test_alpha_lookup_retries_transient_errors. The retry
// itself is tested in internal/minecraft; this checks the status is read
// from alpha.hypixel.net and flattened.
func TestGetAlphaData(t *testing.T) {
	client := &fakeStatus{raw: `{"version": {"name": "1.21", "protocol": 767}, "players": {"max": 500}, "description": "Alpha"}`}
	data, err := GetAlphaData(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}
	if motd, _ := data.Get(KeyMOTD); string(motd) != `"Alpha"` {
		t.Fatalf("MOTD = %s", motd)
	}
	if !slices.Equal(client.hosts, []string{"alpha.hypixel.net"}) {
		t.Fatalf("hosts = %v", client.hosts)
	}
	lookup := &minecraft.LookupError{Host: Host, Err: errors.New("timed out")}
	if _, err := GetAlphaData(context.Background(), &fakeStatus{err: lookup}); !errors.Is(err, lookup) {
		t.Fatalf("err = %v", err)
	}
}

func TestPollSavesTheFirstStatusWithoutAlerts(t *testing.T) {
	db := openDB(t)
	tracker := newTracker(t, db)
	status := `{"MC Version":"1.8","Version Protocol":47,"Max Players":100,"MOTD":"Alpha"}`
	tracker.fetch = func(context.Context) (*store.Map[json.RawMessage], error) { return mapOf(t, status), nil }
	saves := countSaves(db)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, db)) != 0 {
		t.Fatal("the first status sent alerts")
	}
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if *saves != 1 {
		t.Fatalf("saves = %d, want 1: an unchanged status must not be saved", *saves)
	}
	raw, ok, err := db.LoadState(context.Background(), StateName)
	if err != nil || !ok || string(raw) != status {
		t.Fatalf("saved %s %v %v", raw, ok, err)
	}
}

func TestPollAnnouncesAChange(t *testing.T) {
	db := openDB(t)
	tracker := newTracker(t, db)
	statuses := []string{
		`{"MC Version":"1.8","Version Protocol":47,"Max Players":100,"MOTD":"Alpha"}`,
		`{"MC Version":"1.8","Version Protocol":47,"Max Players":200,"MOTD":"Alpha"}`,
		// The same values in another key order and number form are equal.
		`{"MOTD":"Alpha","Max Players":200.0,"Version Protocol":47,"MC Version":"1.8"}`,
	}
	for _, status := range statuses {
		tracker.fetch = func(context.Context) (*store.Map[json.RawMessage], error) { return mapOf(t, status), nil }
		if _, err := tracker.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	alerts := queued(t, db)
	if len(alerts) != len(channels) {
		t.Fatalf("queued %d alerts, want %d", len(alerts), len(channels))
	}
	var embed struct {
		Title  string `json:"title"`
		Fields []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(alerts[0].Embeds[0], &embed); err != nil {
		t.Fatal(err)
	}
	if embed.Title != "Alpha Status Updated!" || len(embed.Fields) != 1 || embed.Fields[0].Name != "Max Players" ||
		embed.Fields[0].Value != "Before: `100`\nAfter: `200`" {
		t.Fatalf("embed = %+v", embed)
	}
	restarted := newTracker(t, db)
	if got, _ := restarted.state.Get(KeyMaxPlayers); string(got) != "200" {
		t.Fatalf("restarted state = %s", got)
	}
}

func TestFailedSaveKeepsTheOldStatus(t *testing.T) {
	db := openDB(t)
	tracker := newTracker(t, db)
	before := `{"MC Version":"1.8","Version Protocol":47,"Max Players":100,"MOTD":"Alpha"}`
	tracker.fetch = func(context.Context) (*store.Map[json.RawMessage], error) { return mapOf(t, before), nil }
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("disk")
	db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointSave {
			return failure
		}
		return nil
	})
	tracker.fetch = func(context.Context) (*store.Map[json.RawMessage], error) {
		return mapOf(t, `{"MC Version":"1.9","Version Protocol":47,"Max Players":100,"MOTD":"Alpha"}`), nil
	}
	if _, err := tracker.Poll(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	if got, _ := tracker.state.Get(KeyVersion); string(got) != `"1.8"` || len(queued(t, db)) != 0 {
		t.Fatalf("a failed save changed the state to %s", got)
	}
	db.SetWriteHook(nil)
	if _, err := tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queued(t, db)) != len(channels) {
		t.Fatal("the retried poll did not queue its alerts")
	}
}

func TestPythonRepr(t *testing.T) {
	tests := map[string]string{
		`"text"`:                             "'text'",
		`"it's"`:                             `"it's"`,
		`47`:                                 "47",
		`-0`:                                 "0",
		`1.5`:                                "1.5",
		`1e3`:                                "1000.0",
		`1e400`:                              "inf",
		`100000000000000000000`:              "100000000000000000000",
		`true`:                               "True",
		`null`:                               "None",
		`[]`:                                 "[]",
		`{"b": [1, "x"], "a": {}}`:           "{'b': [1, 'x'], 'a': {}}",
		`{"extra":[{"text":"A"}],"text":""}`: "{'extra': [{'text': 'A'}], 'text': ''}",
	}
	for raw, want := range tests {
		if got := pyRepr(json.RawMessage(raw)); got != want {
			t.Errorf("pyRepr(%s) = %s, want %s", raw, got, want)
		}
	}
	if pyStr(json.RawMessage(`"Alpha"`)) != "Alpha" || pyStr(nil) != "None" {
		t.Error("pyStr does not print text as is")
	}
}

func TestEqualJSON(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{`1`, `1.0`, true},
		{`{"a":1,"b":2}`, `{"b":2,"a":1}`, true},
		{`"1"`, `1`, false},
		{`[1,2]`, `[2,1]`, false},
		{``, `null`, true},
		// Python compares ints exactly. Found in the phase 3 review.
		{`9007199254740993`, `9007199254740992`, false},
		{`9007199254740993`, `9007199254740992.0`, false},
		{`123456789012345678901234567890`, `123456789012345678901234567890`, true},
		{`true`, `1`, true},
		{`false`, `0.0`, true},
		{`true`, `"true"`, false},
		{`1e400`, `2e400`, true},
		{`[1,true]`, `[1.0,1]`, true},
		{`{"a":{"b":[1]}}`, `{"a":{"b":[1.0]}}`, true},
		{`{"a":1}`, `{"a":1,"b":2}`, false},
		{`null`, `0`, false},
	}
	for _, test := range tests {
		if got := equalJSON(json.RawMessage(test.a), json.RawMessage(test.b)); got != test.want {
			t.Errorf("equalJSON(%s, %s) = %v", test.a, test.b, got)
		}
	}
}

type goldenCase struct {
	Name   string          `json:"name"`
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
	Alerts []goldenAlert   `json:"alerts"`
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
	tracker := &Tracker{subs: &subscriptions.Subscriptions{Alpha: channels}, logger: quiet}
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			alerts := tracker.onStatusUpdate(mapOf(t, string(test.Before)), mapOf(t, string(test.After)))
			checkAlerts(t, alerts, test.Alerts)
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
