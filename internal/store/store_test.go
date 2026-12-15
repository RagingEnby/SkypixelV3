package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// recorder keeps the messages logged through it.
type recorder struct {
	mu      sync.Mutex
	records []slog.Record
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *recorder) Handle(_ context.Context, record slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, record)
	return nil
}
func (r *recorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *recorder) WithGroup(string) slog.Handler      { return r }

func (r *recorder) messages(level slog.Level) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, record := range r.records {
		if record.Level >= level {
			out = append(out, record.Message)
		}
	}
	return out
}

func openDB(t *testing.T, path, legacyDir string) (*DB, *recorder) {
	t.Helper()
	logs := &recorder{}
	db, err := Open(context.Background(), path, legacyDir, slog.New(logs))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, logs
}

func newState[V any](t *testing.T, db *DB, tracker string) *State[V] {
	t.Helper()
	state, err := NewState[V](context.Background(), db, tracker)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func mapOf[V any](pairs ...any) *Map[V] {
	m := NewMap[V](len(pairs) / 2)
	for i := 0; i < len(pairs); i += 2 {
		m.Set(pairs[i].(string), pairs[i+1].(V))
	}
	return m
}

func toPlain[V any](m *Map[V]) map[string]V {
	out := map[string]V{}
	for key, value := range m.All() {
		out[key] = value
	}
	return out
}

type player struct {
	Rank string `json:"rank"`
	Name string `json:"name"`
}

func TestSaveAndReload(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "skypixel.db")
	db, _ := openDB(t, path, "")
	state := newState[player](t, db, "ranks")
	if state.Exists() {
		t.Fatal("a new state exists")
	}
	if err := state.Replace(ctx, mapOf[player]("player", player{Rank: "staff", Name: "Player"}), nil); err != nil {
		t.Fatal(err)
	}
	reopened, _ := openDB(t, path, "")
	reloaded := newState[player](t, reopened, "ranks")
	if !reloaded.Exists() {
		t.Fatal("the saved state does not exist after a reload")
	}
	if !reflect.DeepEqual(toPlain(reloaded.Data()), toPlain(state.Data())) {
		t.Fatalf("reloaded %v, want %v", toPlain(reloaded.Data()), toPlain(state.Data()))
	}
	if newState[json.RawMessage](t, db, "zones").Len() != 0 {
		t.Fatal("an unsaved tracker has state")
	}
}

func TestDatabaseUsesWALMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skypixel.db")
	openDB(t, path, "")
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var mode string
	if err := conn.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal mode %q", mode)
	}
}

var errDisk = errors.New("disk")

func TestReplaceUpdatesMemoryOnlyAfterASuccessfulSave(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	state := newState[int](t, db, "motd")
	if err := state.Replace(ctx, mapOf[int]("old", 1), nil); err != nil {
		t.Fatal(err)
	}
	db.SetWriteHook(func(point WritePoint, _ string) error {
		if point == PointSave {
			return errDisk
		}
		return nil
	})
	if err := state.Replace(ctx, mapOf[int]("new", 2), nil); !errors.Is(err, errDisk) {
		t.Fatalf("Replace() error = %v", err)
	}
	if got := toPlain(state.Data()); !reflect.DeepEqual(got, map[string]int{"old": 1}) {
		t.Fatalf("memory changed to %v", got)
	}
	if got := toPlain(newState[int](t, db, "motd").Data()); !reflect.DeepEqual(got, map[string]int{"old": 1}) {
		t.Fatalf("database changed to %v", got)
	}
	db.SetWriteHook(nil)
	if err := state.Replace(ctx, mapOf[int]("new", 2), nil); err != nil {
		t.Fatal(err)
	}
	if got := toPlain(newState[int](t, db, "motd").Data()); !reflect.DeepEqual(got, map[string]int{"new": 2}) {
		t.Fatalf("database has %v", got)
	}
}

func TestFailedSaveRollsBackTheStateAndItsAlerts(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	state := newState[string](t, db, "version")
	db.SetWriteHook(func(point WritePoint, _ string) error {
		if point == PointSaveAlerts {
			return errors.New("bad alert")
		}
		return nil
	})
	ping := "ping"
	if err := state.Replace(ctx, mapOf[string]("version", "new"), []Alert{{ChannelID: 1, Content: &ping}}); err == nil {
		t.Fatal("the save did not fail")
	}
	if newState[string](t, db, "version").Exists() {
		t.Fatal("the failed save kept its state row")
	}
	due, err := db.DueAlerts(ctx, math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("the failed save kept %d alerts", len(due))
	}
}

func TestConcurrentWatchlistEditsPreserveBothUpdates(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	state := newState[int](t, db, "rankwatchlist")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	db.SetWriteHook(func(point WritePoint, _ string) error {
		if point == PointSave {
			once.Do(func() {
				close(started)
				<-release
			})
		}
		return nil
	})
	errs := make(chan error, 2)
	go func() {
		_, err := state.SetAndSave(ctx, "first", 1, SetOptions[int]{})
		errs <- err
	}()
	<-started
	go func() {
		_, err := state.SetAndSave(ctx, "second", 2, SetOptions[int]{})
		errs <- err
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := state.RemoveAndSave(ctx, "first", AnyValue[int]()); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"second": 2}
	if got := toPlain(state.Data()); !reflect.DeepEqual(got, want) {
		t.Fatalf("memory has %v", got)
	}
	if got := toPlain(newState[int](t, db, "rankwatchlist").Data()); !reflect.DeepEqual(got, want) {
		t.Fatalf("database has %v", got)
	}
}

func TestMappingViewsFollowLoadedAndReplacedData(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	if err := newState[int](t, db, "alpha").Replace(ctx, mapOf[int]("old", 1), nil); err != nil {
		t.Fatal(err)
	}
	state := newState[int](t, db, "alpha")
	if keys := state.Data().Keys(); !reflect.DeepEqual(keys, []string{"old"}) {
		t.Fatalf("keys %v", keys)
	}
	state.ResetLocal(mapOf[int]("new", 2))
	var keys []string
	var values []int
	for key, value := range state.Data().All() {
		keys = append(keys, key)
		values = append(values, value)
	}
	if !reflect.DeepEqual(keys, []string{"new"}) || !reflect.DeepEqual(values, []int{2}) {
		t.Fatalf("keys %v values %v", keys, values)
	}
}

// Python: test_cancelled_save_commits_before_releasing_the_lock. A save whose
// context is cancelled still commits, and the next save waits for it.
func TestCancelledSaveCommitsBeforeReleasingTheLock(t *testing.T) {
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	state := newState[int](t, db, "jobs")
	started, release := make(chan struct{}), make(chan struct{})
	secondStarted := make(chan struct{})
	var saves int
	var mu sync.Mutex
	db.SetWriteHook(func(point WritePoint, _ string) error {
		if point != PointSave {
			return nil
		}
		mu.Lock()
		saves++
		n := saves
		mu.Unlock()
		if n == 1 {
			close(started)
			<-release
		} else {
			close(secondStarted)
		}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- state.Replace(ctx, mapOf[int]("first", 1), nil) }()
	<-started
	cancel()
	second := make(chan error, 1)
	go func() { second <- state.Replace(context.Background(), mapOf[int]("second", 2), nil) }()
	select {
	case <-secondStarted:
		t.Fatal("the second save started before the first one finished")
	case <-first:
		t.Fatal("the first save returned before its write finished")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("the cancelled save failed: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if got := toPlain(newState[int](t, db, "jobs").Data()); !reflect.DeepEqual(got, map[string]int{"second": 2}) {
		t.Fatalf("database has %v", got)
	}
}

// Python: test_a_failed_write_keeps_the_caller_cancelled. Go has no task
// cancellation, so the equivalent promise is that a cancelled context
// neither skips nor interrupts a write, and its error still reaches the
// caller.
func TestCancelledContextDoesNotSkipOrHideAWrite(t *testing.T) {
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := db.Commit(ctx, "zones", map[string][]string{"zones": {}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.LoadState(context.Background(), "zones"); !ok {
		t.Fatal("a cancelled context skipped the write")
	}
	db.SetWriteHook(func(WritePoint, string) error { return errors.New("database is locked") })
	if err := db.Commit(ctx, "zones", map[string]int{}, nil); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("Commit() error = %v", err)
	}
}

func TestSetAndSaveConditions(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	state := newState[player](t, db, "rankwatchlist")
	a := player{Name: "A", Rank: "staff"}
	tests := []struct {
		name    string
		key     string
		value   player
		options SetOptions[player]
		want    bool
	}{
		{"adds a missing key", "a", a, SetOptions[player]{Expected: Missing[player]()}, true},
		{"refuses a present key with Missing", "a", a, SetOptions[player]{Expected: Missing[player]()}, false},
		{"refuses a key holding another value", "a", player{Name: "B"}, SetOptions[player]{Expected: Holding(player{Name: "C"})}, false},
		{"replaces a key holding the value", "a", player{Name: "A2"}, SetOptions[player]{Expected: Holding(a)}, true},
		{"refuses a new key when full", "b", a, SetOptions[player]{MaxSize: 1}, false},
		{"replaces an existing key when full", "a", a, SetOptions[player]{MaxSize: 1}, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := state.SetAndSave(ctx, test.key, test.value, test.options)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("SetAndSave() = %v, want %v", got, test.want)
			}
		})
	}
	if removed, _ := state.RemoveAndSave(ctx, "a", Holding(player{Name: "other"})); removed {
		t.Fatal("removed a key holding another value")
	}
	if removed, _ := state.RemoveAndSave(ctx, "missing", AnyValue[player]()); removed {
		t.Fatal("removed a missing key")
	}
	if removed, _ := state.RemoveAndSave(ctx, "a", Holding(a)); !removed {
		t.Fatal("did not remove a key holding the value")
	}
}

func TestStateKeepsKeyOrderLikeAPythonDict(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "skypixel.db")
	db, _ := openDB(t, path, "")
	state := newState[int](t, db, "rankwatchlist")
	for _, key := range []string{"zeta", "alpha", "mid"} {
		if _, err := state.SetAndSave(ctx, key, 1, SetOptions[int]{}); err != nil {
			t.Fatal(err)
		}
	}
	// Setting an existing key keeps its place; removing closes the gap.
	if _, err := state.SetAndSave(ctx, "zeta", 2, SetOptions[int]{}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.RemoveAndSave(ctx, "alpha", AnyValue[int]()); err != nil {
		t.Fatal(err)
	}
	document, _, _ := db.LoadState(ctx, "rankwatchlist")
	if string(document) != `{"zeta":2,"mid":1}` {
		t.Fatalf("saved %s", document)
	}
	if keys := newState[int](t, db, "rankwatchlist").Data().Keys(); !reflect.DeepEqual(keys, []string{"zeta", "mid"}) {
		t.Fatalf("reloaded keys %v", keys)
	}
}

func TestAlertPayloadMatchesPythonShape(t *testing.T) {
	ping := "ping"
	tests := []struct {
		name  string
		alert Alert
		want  string
	}{
		{"no content or embeds", Alert{ChannelID: 1}, `{"content":null,"embeds":[]}`},
		{"empty content", Alert{ChannelID: 1, Content: new(string)}, `{"content":"","embeds":[]}`},
		{"embed", Alert{ChannelID: 1, Content: &ping, Embeds: []*discordgo.MessageEmbed{{Title: "Alert <&>"}}}, `{"content":"ping","embeds":[{"title":"Alert <&>"}]}`},
		{"non-ASCII", Alert{ChannelID: 1, Embeds: []*discordgo.MessageEmbed{{Description: "`old` ➡ `new`"}}}, `{"content":null,"embeds":[{"description":"` + "`old` \\u27a1 `new`" + `"}]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := test.alert.Payload()
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != test.want {
				t.Fatalf("Payload() = %s, want %s", got, test.want)
			}
		})
	}
}

func TestDueAlertsReadPythonWrittenRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "skypixel.db")
	db, _ := openDB(t, path, "")
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// json.dumps writes spaces after separators and escapes non-ASCII.
	if _, err := conn.Exec(`INSERT INTO outbox (tracker, channel_id, thread_id, payload, next_try, created_at)
		VALUES ('version', 5, NULL, '{"content": "<@&1>", "embeds": [{"type": "rich", "description": "➡", "color": 0}]}', 10.0, 9.5),
		       ('version', 6, 7, '{"content": null, "embeds": []}', 20.0, 9.5)`); err != nil {
		t.Fatal(err)
	}
	due, err := db.DueAlerts(ctx, 15)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ChannelID != 5 || due[0].ThreadID != 0 || *due[0].Content != "<@&1>" || due[0].CreatedAt != 9.5 {
		t.Fatalf("due = %+v", due)
	}
	var embed discordgo.MessageEmbed
	if err := json.Unmarshal(due[0].Embeds[0], &embed); err != nil || embed.Description != "➡" || embed.Type != "rich" {
		t.Fatalf("embed = %+v, %v", embed, err)
	}
	all, err := db.DueAlerts(ctx, math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[1].ThreadID != 7 || all[1].Content != nil || len(all[1].Embeds) != 0 {
		t.Fatalf("all = %+v", all)
	}
}

func TestDueAlertsSkipsAndKillsARowWithABadPayload(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "skypixel.db")
	db, logs := openDB(t, path, "")
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO outbox (id, tracker, channel_id, thread_id, payload, attempts, next_try, created_at)
		VALUES (1, 'version', 5, NULL, '{"content": "a", "embeds": []}', 0, 1.0, 1.0),
		       (2, 'version', 5, NULL, 'not json', 3, 1.0, 1.0),
		       (3, 'version', 6, NULL, '{"content": "b", "embeds": []}', 0, 1.0, 1.0)`); err != nil {
		t.Fatal(err)
	}
	due, err := db.DueAlerts(ctx, math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 2 || due[0].ID != 1 || due[1].ID != 3 {
		t.Fatalf("due = %+v", due)
	}
	logged := logs.messages(slog.LevelError)
	if len(logged) != 1 || !strings.Contains(logged[0], "alert 2") {
		t.Fatalf("errors = %q", logged)
	}
	var dead, attempts int
	var sentAt sql.NullFloat64
	if err := conn.QueryRow("SELECT dead, attempts, sent_at FROM outbox WHERE id = 2").Scan(&dead, &attempts, &sentAt); err != nil {
		t.Fatal(err)
	}
	if dead != 1 || attempts != 3 || sentAt.Valid {
		t.Fatalf("row 2 dead=%d attempts=%d sent_at=%v", dead, attempts, sentAt)
	}
	// The dead row is not read again, so it logs no second error.
	again, err := db.DueAlerts(ctx, math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 2 || len(logs.messages(slog.LevelError)) != 1 {
		t.Fatalf("again = %+v, errors = %q", again, logs.messages(slog.LevelError))
	}
}

func TestOutboxUpdates(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "skypixel.db")
	db, _ := openDB(t, path, "")
	alerts := []Alert{{ChannelID: 1}, {ChannelID: 2}, {ChannelID: 3}}
	if err := db.Commit(ctx, "test", map[string]int{}, alerts); err != nil {
		t.Fatal(err)
	}
	select {
	case <-db.AlertsSaved():
	default:
		t.Fatal("saving alerts did not signal the sender")
	}
	due, _ := db.DueAlerts(ctx, math.Inf(1))
	if err := db.MarkSent(ctx, due[0].ID, 100); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkFailed(ctx, due[1].ID, 1, math.Inf(1)); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDead(ctx, due[2].ID, 4); err != nil {
		t.Fatal(err)
	}
	if left, _ := db.DueAlerts(ctx, Now()+1); len(left) != 0 {
		t.Fatalf("%d alerts still due", len(left))
	}
	if err := db.Prune(ctx, Now()+1); err != nil {
		t.Fatal(err)
	}
	conn, _ := sql.Open("sqlite", path)
	defer conn.Close()
	var count int
	if err := conn.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&count); err != nil {
		t.Fatal(err)
	}
	// Prune keeps the alert that is waiting to retry.
	if count != 1 {
		t.Fatalf("%d rows after pruning", count)
	}
}

// Migration tests.

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readDir(t *testing.T, dir string, skipDatabase bool) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		if skipDatabase && strings.HasPrefix(entry.Name(), "skypixel.db") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(data)
	}
	return files
}

func TestFirstStartImportsEveryStateFileAndKeepsTheFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range LegacyStateFiles {
		writeFile(t, dir, name+".json", `{"key": "`+name+`"}`)
	}
	writeFile(t, dir, "items.json", `{"items": []}`)
	before := readDir(t, dir, false)
	db, logs := openDB(t, filepath.Join(dir, "skypixel.db"), dir)
	for _, name := range LegacyStateFiles {
		state := newState[string](t, db, name)
		if got := toPlain(state.Data()); !reflect.DeepEqual(got, map[string]string{"key": name}) {
			t.Fatalf("%s state %v", name, got)
		}
	}
	if newState[json.RawMessage](t, db, "items").Exists() {
		t.Fatal("items.json was imported as state")
	}
	after := readDir(t, dir, true)
	want := map[string]string{}
	for name, content := range before {
		if name == "items.json" {
			want[name] = content
		} else {
			want[name+LegacySuffix] = content
		}
	}
	if !reflect.DeepEqual(after, want) {
		t.Fatalf("files after import %v, want %v", after, want)
	}
	imported := 0
	for _, message := range logs.messages(slog.LevelInfo) {
		if strings.Contains(message, "Imported") {
			imported++
		}
	}
	if imported != len(LegacyStateFiles) {
		t.Fatalf("%d import lines, want %d", imported, len(LegacyStateFiles))
	}
}

func TestImportKeepsKeyOrder(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "ranks.json", `{"b": {"rank": "staff"}, "a": {"rank": "mcp"}, "c": {"rank": "youtube"}}`)
	db, _ := openDB(t, filepath.Join(dir, "skypixel.db"), dir)
	if keys := newState[json.RawMessage](t, db, "ranks").Data().Keys(); !reflect.DeepEqual(keys, []string{"b", "a", "c"}) {
		t.Fatalf("keys %v", keys)
	}
}

func TestMissingAndEmptyFilesKeepFirstRunDetection(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "jobs.json", `{}`)
	db, _ := openDB(t, filepath.Join(dir, "skypixel.db"), dir)
	jobs := newState[json.RawMessage](t, db, "jobs")
	if !jobs.Exists() || jobs.Len() != 0 {
		t.Fatalf("jobs exists=%v len=%d", jobs.Exists(), jobs.Len())
	}
	if newState[json.RawMessage](t, db, "firesales").Exists() {
		t.Fatal("firesales exists without a file")
	}
}

func TestPendingAlertsAreImportedAndDeliveredOnesAreSkipped(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "notifications.json", `{
		"event:sent": {"channel_id": 1, "content": "a", "embeds": []},
		"event:pending": {"channel_id": 2, "thread_id": 3, "content": "ping", "embeds": [{"title": "Alert"}], "event_id": "event", "created_at": 1234.5},
		"event:no-age": {"channel_id": 6, "content": "old", "embeds": []},
		"broken": {"content": "no channel"},
		"bad-time": {"channel_id": 4, "created_at": "yesterday"},
		"bad-embeds": {"channel_id": 5, "embeds": {"title": "Alert"}}
	}`)
	writeFile(t, dir, "notifications.events.json", `{"event": {"complete": false, "delivered": ["event:sent"]}}`)
	db, logs := openDB(t, filepath.Join(dir, "skypixel.db"), dir)
	pending, err := db.DueAlerts(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("%d pending alerts", len(pending))
	}
	first := pending[0]
	if first.ChannelID != 2 || first.ThreadID != 3 || *first.Content != "ping" ||
		len(first.Embeds) != 1 || string(first.Embeds[0]) != `{"title":"Alert"}` || first.CreatedAt != 1234.5 {
		t.Fatalf("first = %+v (%s)", first, first.Embeds)
	}
	// A message saved before messages recorded their age gets a full window.
	if pending[1].ChannelID != 6 || pending[1].CreatedAt < Now()-60 {
		t.Fatalf("second = %+v", pending[1])
	}
	if !strings.Contains(strings.Join(logs.messages(slog.LevelInfo), "\n"), "Imported 2 pending alerts") {
		t.Fatalf("logs %v", logs.messages(slog.LevelInfo))
	}
	if _, err := os.Stat(filepath.Join(dir, "notifications.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("notifications.json kept its name")
	}
	for _, name := range []string{"notifications.json", "notifications.events.json"} {
		if _, err := os.Stat(filepath.Join(dir, name+LegacySuffix)); err != nil {
			t.Fatalf("%s was not renamed: %v", name, err)
		}
	}
}

func TestALostDatabaseDoesNotImportTheOldFilesAgain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "skypixel.db")
	writeFile(t, dir, "version.json", `{"version": "one"}`)
	writeFile(t, dir, "notifications.json", `{"a": {"channel_id": 1, "embeds": []}}`)
	first, _ := openDB(t, path, dir)
	_ = first.Close()
	matches, _ := filepath.Glob(filepath.Join(dir, "skypixel.db*"))
	for _, match := range matches {
		if err := os.Remove(match); err != nil {
			t.Fatal(err)
		}
	}
	db, _ := openDB(t, path, dir)
	if newState[json.RawMessage](t, db, "version").Exists() {
		t.Fatal("the old version file was imported again")
	}
	if due, _ := db.DueAlerts(context.Background(), math.Inf(1)); len(due) != 0 {
		t.Fatal("the old alerts were imported again")
	}
}

func TestImportRunsOnlyOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "skypixel.db")
	writeFile(t, dir, "version.json", `{"version": "one"}`)
	first, _ := openDB(t, path, dir)
	_ = first.Close()
	writeFile(t, dir, "version.json", `{"version": "two"}`)
	writeFile(t, dir, "notifications.json", `{"a": {"channel_id": 1, "embeds": []}}`)
	db, _ := openDB(t, path, dir)
	if value, _ := newState[string](t, db, "version").Get("version"); value != "one" {
		t.Fatalf("version %q", value)
	}
	if due, _ := db.DueAlerts(context.Background(), math.Inf(1)); len(due) != 0 {
		t.Fatal("the second notifications file was imported")
	}
}

func TestCorruptFileStopsTheImportAndALaterStartRetriesIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "skypixel.db")
	writeFile(t, dir, "version.json", `{"version": "one"}`)
	writeFile(t, dir, "ranks.json", `{"unfinished":`)
	_, err := Open(context.Background(), path, dir, slog.New(&recorder{}))
	var storageErr *Error
	if !errors.As(err, &storageErr) {
		t.Fatalf("Open() error = %v, want a storage error", err)
	}
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := conn.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	var tables int
	if err := conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if version != 0 || tables != 0 {
		t.Fatalf("version %d, %d tables after a failed import", version, tables)
	}
	writeFile(t, dir, "ranks.json", `{"a": {"name": "A", "rank": "staff"}}`)
	db, _ := openDB(t, path, dir)
	if value, _ := newState[string](t, db, "version").Get("version"); value != "one" {
		t.Fatalf("version %q", value)
	}
	if !newState[json.RawMessage](t, db, "ranks").Has("a") {
		t.Fatal("ranks were not imported")
	}
}

// Python: test_trackers_read_the_imported_state. The tracker side belongs to
// the wave 2 tracker ports; this checks what the trackers read.
func TestTrackersReadTheImportedState(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "firesales.json", `{}`)
	writeFile(t, dir, "ranks.json", `{}`)
	db, _ := openDB(t, filepath.Join(dir, "skypixel.db"), dir)
	for _, name := range []string{"firesales", "ranks"} {
		state := newState[json.RawMessage](t, db, name)
		if !state.Exists() || state.Len() != 0 {
			t.Fatalf("%s exists=%v len=%d", name, state.Exists(), state.Len())
		}
	}
}

// JSON file tests. The item catalog cache is still a JSON file.

func TestJSONSaveAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "items.json")
	if err := WriteJSON(context.Background(), path, map[string]int{"value": 1}, 2); err != nil {
		t.Fatal(err)
	}
	data, err := ReadJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	if value, _ := data.Get("value"); string(value) != "1" || data.Len() != 1 {
		t.Fatalf("read %v", toPlain(data))
	}
	missing, err := ReadJSON(filepath.Join(filepath.Dir(path), "missing.json"))
	if err != nil || missing.Len() != 0 {
		t.Fatalf("missing file read %v, %v", missing, err)
	}
}

func TestJSONMatchesPythonIndentedOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "items.json")
	data := mapOf[any]("items", []map[string]string{{"id": "A", "name": "Ä <b>"}}, "empty", []int{})
	if err := WriteJSON(context.Background(), path, data, 2); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	// json.dumps({"items": [{"id": "A", "name": "Ä <b>"}], "empty": []}, indent=2)
	want := "{\n  \"items\": [\n    {\n      \"id\": \"A\",\n      \"name\": \"\\u00c4 <b>\"\n    }\n  ],\n  \"empty\": []\n}"
	if string(got) != want {
		t.Fatalf("wrote %q, want %q", got, want)
	}
}

func TestJSONSaveKeepsTheExistingFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "items.json")
	writeFile(t, filepath.Dir(path), "items.json", "{}")
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(context.Background(), path, map[string]int{"value": 1}, 2); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
}

func TestJSONFailedReplacePreservesTheOriginalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "items.json")
	writeFile(t, dir, "items.json", `{"old": 1}`)
	failed := func(string, string) error { return errors.New("disk failure") }
	if err := writeAtomic(path, []byte(`{"new": 2}`), failed); err == nil {
		t.Fatal("the write did not fail")
	}
	if got := readDir(t, dir, false); !reflect.DeepEqual(got, map[string]string{"items.json": `{"old": 1}`}) {
		t.Fatalf("folder has %v", got)
	}
}

// Python: test_cancelled_write_finishes_before_the_caller_sees_the_cancel.
func TestJSONWriteFinishesWithACancelledContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "items.json")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WriteJSON(ctx, path, map[string]int{"value": 1}, 2); err != nil {
		t.Fatal(err)
	}
	if data, _ := ReadJSON(path); !data.Has("value") {
		t.Fatal("the write did not finish")
	}
}

func TestJSONCorruptFileIsNotSilentlyDiscarded(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "items.json", `{"unfinished":`)
	_, err := ReadJSON(filepath.Join(dir, "items.json"))
	var storageErr *Error
	if !errors.As(err, &storageErr) || !strings.HasPrefix(storageErr.Message, "Cannot read JSON from ") {
		t.Fatalf("ReadJSON() error = %v", err)
	}
	if got := readDir(t, dir, false)["items.json"]; got != `{"unfinished":` {
		t.Fatalf("file changed to %q", got)
	}
}

func TestJSONNonObjectFileIsRejected(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "items.json", `[]`)
	_, err := ReadJSON(filepath.Join(dir, "items.json"))
	var storageErr *Error
	if !errors.As(err, &storageErr) || !strings.HasPrefix(storageErr.Message, "Expected a JSON object in ") {
		t.Fatalf("ReadJSON() error = %v", err)
	}
}

func TestJSONFileWithoutDirectoryComponent(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := WriteJSON(context.Background(), "missing-test-state.json", map[string]int{"value": 1}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("missing-test-state.json"); err != nil {
		t.Fatal(err)
	}
}

func TestStateRejectsTrailingDataBeforeAnotherSave(t *testing.T) {
	db, _ := openDB(t, filepath.Join(t.TempDir(), "state.db"), "")
	ctx := t.Context()
	for _, suffix := range []string{`{"second":2}`, "null", "junk", "{"} {
		raw := json.RawMessage(`{"first":1}` + suffix)
		if err := db.Commit(ctx, "review", raw, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := NewState[json.RawMessage](ctx, db, "review"); err == nil {
			t.Errorf("accepted %s", raw)
		}
		if got, _, err := db.LoadState(ctx, "review"); err != nil || string(got) != string(raw) {
			t.Fatalf("state changed to %s, err %v", got, err)
		}
	}
	var data Map[json.RawMessage]
	if err := data.UnmarshalJSON([]byte("{\"first\":NaN} \n")); err != nil {
		t.Fatal(err)
	}
}

func TestBadMetadataDoesNotBlockOtherAlerts(t *testing.T) {
	db, logs := openDB(t, filepath.Join(t.TempDir(), "skypixel.db"), "")
	_, err := db.sql.Exec(`INSERT INTO outbox (tracker, channel_id, thread_id, payload, attempts, next_try, created_at)
		VALUES ('a', 1, NULL, '{}', 0, 1, 1),
		       ('a', 'bad', NULL, '{}', 3, 1, 1),
		       ('a', 2, 'bad', '{}', 0, 1, 1),
		       ('a', 2, NULL, '{}', 'bad', 1, 1),
		       ('a', 2, NULL, '{}', 0, 1, 'bad'),
		       ('a', 3, NULL, '{}', 0, 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		due, err := db.DueAlerts(t.Context(), 2)
		if err != nil || len(due) != 2 || due[0].ID != 1 || due[1].ID != 6 {
			t.Fatalf("due alerts %v, error %v", due, err)
		}
	}
	var dead int
	if err := db.sql.QueryRow("SELECT count(*) FROM outbox WHERE dead = 1").Scan(&dead); err != nil {
		t.Fatal(err)
	}
	if dead != 4 || len(logs.messages(slog.LevelError)) != 4 {
		t.Fatalf("dead=%d, errors=%v", dead, logs.messages(slog.LevelError))
	}
}
