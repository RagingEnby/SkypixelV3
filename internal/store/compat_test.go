package store_test

// The storage compatibility checks open a copy of a real storage folder with
// the Go bot's own loaders, and trade writes with the Python bot's storage
// module. They prove the Go bot can take over the Python bot's storage folder
// without losing data, and that the Python bot can still read what Go wrote.
//
// They run only when SKYPIXEL_COMPAT_STORAGE names a copy of a storage
// folder: skypixel.db (made with sqlite3 "<src> .backup <dst>"), items.json,
// and the *.migrated files. Each test copies that folder into a temporary
// folder first, so the copy is never changed. The Python checks also need
// SKYPIXEL_COMPAT_PYTHON, the Python bot's interpreter. SKYPIXEL_COMPAT_OUT,
// when set, is a folder for the report and the documents that differ.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	loggercmd "github.com/RagingEnby/SkypixelV3/internal/commands/logger"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/alpha"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/auctionhouse"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/firesale"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/job"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/motd"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/version"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/zone"
	"github.com/RagingEnby/SkypixelV3/internal/types"
	// The pure Go SQLite driver, for the raw row counts.
	_ "modernc.org/sqlite"
)

const (
	compatStorageEnv string = "SKYPIXEL_COMPAT_STORAGE"
	compatPythonEnv  string = "SKYPIXEL_COMPAT_PYTHON"
	compatOutEnv     string = "SKYPIXEL_COMPAT_OUT"
	compatDatabase   string = "skypixel.db"
	compatItems      string = "items.json"
)

// compatTrackers are the state rows the Python bot keeps, dmnotices included.
var compatTrackers []string = slices.Clone(store.LegacyStateFiles[:])

// compatPythonScript reads and writes the copy with the Python bot's own
// storage module. Its first argument is the repository root.
const compatPythonScript string = `
import datetime
import json
import math
import sys

repo, mode = sys.argv[1], sys.argv[2]
sys.path.insert(0, repo)

import disnake

from skypixel.storage.database import Alert, Database


def compact(value):
    return json.dumps(value, separators=(",", ":"))


def read(path, trackers):
    from skypixel.trackers.jobtracker import Job
    from skypixel.trackers.ranktracker import watched_rankname

    database = Database(path)
    states = {}
    problems = []
    for tracker in trackers:
        exists, data = database.load_state(tracker)
        states[tracker] = {"exists": exists, "json": compact(data), "keys": list(data)}
        for key, value in data.items():
            try:
                if tracker == "jobs":
                    Job.from_dict(value)
                elif tracker == "rankwatchlist":
                    watched_rankname(value)
            except Exception as error:
                problems.append(f"{tracker}[{key}]: {error!r}")
    due = []
    for pending in database._due_alerts(math.inf):
        embeds = list(pending.alert.embeds)
        due.append(
            {
                "id": pending.id,
                "channel_id": pending.alert.channel_id,
                "thread_id": pending.alert.thread_id,
                "content": pending.alert.content,
                "embeds": embeds,
                "disnake": [disnake.Embed.from_dict(embed).to_dict() for embed in embeds],
                "attempts": pending.attempts,
            }
        )
    print(json.dumps({"states": states, "due": due, "problems": problems}))


def embed_for(tracker):
    embed = disnake.Embed(
        title=f"Python {tracker}",
        description="§a Python <&> ✓",
        color=0x55FF55,
        url=f"https://example.com/{tracker}",
        timestamp=datetime.datetime(2026, 12, 10, 12, 0, tzinfo=datetime.UTC),
    )
    embed.add_field(name="Field", value="Value", inline=False)
    embed.add_field(name="Inline", value="1")
    embed.set_footer(text="Footer", icon_url="https://example.com/footer.png")
    embed.set_thumbnail(url="https://example.com/thumb.png")
    embed.set_author(name="Author", url="https://example.com/a", icon_url="https://example.com/a.png")
    return embed.to_dict()


def write(path, spec_path):
    from skypixel.trackers.jobtracker import Job

    with open(spec_path) as file:
        spec = json.load(file)
    database = Database(path)
    embeds = {}
    for change in spec:
        tracker = change["tracker"]
        exists, data = database.load_state(tracker)
        for pair in change["values"]:
            value = pair["value"]
            if tracker == "jobs":
                value = Job.from_dict(value).to_dict()
            data[pair["key"]] = value
        embed = embed_for(tracker)
        embeds[tracker] = embed
        alerts = [
            Alert(alert["channel_id"], alert["content"], (embed,), alert["thread_id"])
            for alert in change["alerts"]
        ]
        database._save(tracker, data, alerts)
    print(json.dumps({"embeds": embeds}))


def items(path):
    from skypixel.clients.hypixel import item_id, validate_items
    from skypixel.storage.json_store import read_json

    loaded = validate_items(read_json(path))
    print(json.dumps({"count": len(loaded), "ids": [item_id(item) for item in loaded]}))


if mode == "read":
    read(sys.argv[3], json.loads(sys.argv[4]))
elif mode == "write":
    write(sys.argv[3], sys.argv[4])
elif mode == "items":
    items(sys.argv[3])
else:
    sys.exit(f"unknown mode {mode}")
`

// compatCopy copies the storage folder named by SKYPIXEL_COMPAT_STORAGE into
// a temporary folder and returns it. It skips the test when the variable is
// not set.
func compatCopy(t *testing.T) string {
	t.Helper()
	source := os.Getenv(compatStorageEnv)
	if source == "" {
		t.Skipf("set %s to a copy of a storage folder to run the storage compatibility checks", compatStorageEnv)
	}
	// The live folder has the bot's log next to the database. Copying a
	// database file that another process writes can tear it.
	if _, err := os.Stat(filepath.Join(source, "skypixel.log")); err == nil {
		t.Fatalf("%s has skypixel.log, so it looks like a live storage folder. Copy the database with sqlite3 .backup and point %s at the copy.",
			source, compatStorageEnv)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		t.Fatalf("read %s: %v", source, err)
	}
	dir := t.TempDir()
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		// A WAL file left by a reader of the copy holds committed pages.
		if name != compatDatabase && name != compatDatabase+"-wal" && name != compatItems &&
			!strings.HasSuffix(name, store.LegacySuffix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatalf("copy %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, compatDatabase)); err != nil {
		t.Fatalf("%s has no %s", source, compatDatabase)
	}
	return dir
}

type compatPython struct {
	python string
	repo   string
}

// compatPythonEnvironment returns the Python bot's interpreter and the
// repository root, or skips the test.
func compatPythonEnvironment(t *testing.T) compatPython {
	t.Helper()
	python := os.Getenv(compatPythonEnv)
	if python == "" {
		t.Skipf("set %s to the Python bot's interpreter to run the Python checks", compatPythonEnv)
	}
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "skypixel", "storage", "database.py")); err != nil {
		t.Fatalf("cannot find the Python bot in %s: %v", repo, err)
	}
	return compatPython{python: python, repo: repo}
}

// run runs the script in isolated mode without writing bytecode, so the
// repository stays untouched.
func (p compatPython) run(ctx context.Context, t *testing.T, args ...string) []byte {
	t.Helper()
	command := exec.CommandContext(ctx, p.python, append([]string{"-I", "-B", "-c", compatPythonScript, p.repo}, args...)...)
	command.Dir = t.TempDir()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	out, err := command.Output()
	if err != nil {
		t.Fatalf("python %s: %v\n%s", args[0], err, stderr.String())
	}
	return out
}

type pythonState struct {
	Exists bool     `json:"exists"`
	JSON   string   `json:"json"`
	Keys   []string `json:"keys"`
}

type pythonAlert struct {
	ID        int64             `json:"id"`
	ChannelID int64             `json:"channel_id"`
	ThreadID  *int64            `json:"thread_id"`
	Content   *string           `json:"content"`
	Embeds    []json.RawMessage `json:"embeds"`
	Disnake   []json.RawMessage `json:"disnake"`
	Attempts  int               `json:"attempts"`
}

type pythonRead struct {
	States   map[string]pythonState `json:"states"`
	Due      []pythonAlert          `json:"due"`
	Problems []string               `json:"problems"`
}

func (p compatPython) read(ctx context.Context, t *testing.T, path string) pythonRead {
	t.Helper()
	trackers, err := json.Marshal(slices.Clone(compatTrackers))
	if err != nil {
		t.Fatal(err)
	}
	var result pythonRead
	if err := json.Unmarshal(p.run(ctx, t, "read", path, string(trackers)), &result); err != nil {
		t.Fatalf("decode the Python read: %v", err)
	}
	return result
}

// compatReport logs findings and saves them in SKYPIXEL_COMPAT_OUT.
type compatReport struct {
	t     *testing.T
	dir   string
	mu    sync.Mutex
	lines []string
}

func newCompatReport(t *testing.T) *compatReport {
	report := &compatReport{t: t}
	if out := os.Getenv(compatOutEnv); out != "" {
		report.dir = filepath.Join(out, strings.ReplaceAll(t.Name(), "/", "_"))
		if err := os.MkdirAll(report.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			report.mu.Lock()
			defer report.mu.Unlock()
			text := strings.Join(report.lines, "\n") + "\n"
			if err := os.WriteFile(filepath.Join(report.dir, "report.txt"), []byte(text), 0o644); err != nil {
				t.Error(err)
			}
		})
	}
	return report
}

func (r *compatReport) add(format string, args ...any) {
	r.t.Helper()
	line := fmt.Sprintf(format, args...)
	r.t.Log(line)
	r.mu.Lock()
	r.lines = append(r.lines, line)
	r.mu.Unlock()
}

func (r *compatReport) save(name string, data []byte) {
	if r.dir == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(r.dir, name), data, 0o644); err != nil {
		r.t.Error(err)
	}
}

// logBuffer collects the bot's log lines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// notable returns the warnings and errors.
func (b *logBuffer) notable() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var lines []string
	for line := range strings.SplitSeq(b.buf.String(), "\n") {
		if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
			lines = append(lines, line)
		}
	}
	return lines
}

func newCompatLogger() (*slog.Logger, *logBuffer) {
	buffer := &logBuffer{}
	return slog.New(slog.NewTextHandler(buffer, &slog.HandlerOptions{Level: slog.LevelDebug})), buffer
}

// rowCounts is a summary of the database read with plain SQL.
type rowCounts struct {
	UserVersion int
	// States maps each state row to the SHA-256 of its JSON text.
	States  map[string]string
	Outbox  int
	Pending int
	Sent    int
	Dead    int
	MaxID   int64
}

func (c rowCounts) String() string {
	return fmt.Sprintf("user_version %d, %d state rows, %d outbox rows (%d pending, %d sent, %d dead), max outbox id %d",
		c.UserVersion, len(c.States), c.Outbox, c.Pending, c.Sent, c.Dead, c.MaxID)
}

func readCounts(t *testing.T, path string) rowCounts {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(30000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	counts := rowCounts{States: map[string]string{}}
	if err := db.QueryRow("PRAGMA user_version").Scan(&counts.UserVersion); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT tracker, json FROM state")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var tracker, document string
		if err := rows.Scan(&tracker, &document); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(document))
		counts.States[tracker] = hex.EncodeToString(sum[:])
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	var maxID sql.NullInt64
	err = db.QueryRow("SELECT count(*), coalesce(sum(sent_at IS NULL AND dead = 0), 0), "+
		"coalesce(sum(sent_at IS NOT NULL), 0), coalesce(sum(dead), 0), max(id) FROM outbox").
		Scan(&counts.Outbox, &counts.Pending, &counts.Sent, &counts.Dead, &maxID)
	if err != nil {
		t.Fatal(err)
	}
	counts.MaxID = maxID.Int64
	return counts
}

// rawState reads one state row's JSON text with plain SQL.
func rawState(t *testing.T, path, tracker string) (string, bool) {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(30000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var document string
	err = db.QueryRow("SELECT json FROM state WHERE tracker = ?", tracker).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return document, true
}

type jsonMatch int

const (
	// sameBytes: the compact forms are byte for byte equal.
	sameBytes jsonMatch = iota
	// sameTokens: every key, value, and key order is equal, but a string is
	// escaped differently, such as & for &.
	sameTokens
	// different: a value, a key, or the key order changed.
	different
)

func (m jsonMatch) String() string {
	switch m {
	case sameBytes:
		return "byte-identical"
	case sameTokens:
		return "same values and key order, different escapes"
	default:
		return "DIFFERENT"
	}
}

// compareJSON compares two JSON texts, ignoring whitespace outside strings.
// Numbers are compared as written, so 1 and 1.0 differ, as they do for
// Python's json.loads.
func compareJSON(python, golang []byte) (jsonMatch, string) {
	var a, b bytes.Buffer
	if err := json.Compact(&a, python); err != nil {
		return different, "the Python JSON is invalid: " + err.Error()
	}
	if err := json.Compact(&b, golang); err != nil {
		return different, "the Go JSON is invalid: " + err.Error()
	}
	if bytes.Equal(a.Bytes(), b.Bytes()) {
		return sameBytes, ""
	}
	where := firstDifference(a.Bytes(), b.Bytes())
	left, errLeft := jsonTokens(a.Bytes())
	right, errRight := jsonTokens(b.Bytes())
	if errLeft == nil && errRight == nil && slices.Equal(left, right) {
		return sameTokens, where
	}
	return different, where
}

func jsonTokens(data []byte) ([]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var tokens []any
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return tokens, nil
		}
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
}

func firstDifference(a, b []byte) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	window := func(data []byte) string {
		start, end := max(i-60, 0), min(i+60, len(data))
		return string(data[start:end])
	}
	return fmt.Sprintf("first difference at byte %d (python %d bytes, go %d bytes)\n  python: …%s…\n  go:     …%s…",
		i, len(a), len(b), window(a), window(b))
}

// decodeAny decodes JSON with numbers kept as written.
func decodeAny(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// jsonDiffs lists the paths where two JSON values differ, ignoring object
// key order. Discord ignores the key order of an embed.
func jsonDiffs(path string, want, got any, out *[]string) {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: was %s, now %s", path, short(want), short(got)))
			return
		}
		for _, key := range sortedKeys(w) {
			if _, ok := g[key]; !ok {
				*out = append(*out, fmt.Sprintf("%s.%s: dropped (was %s)", path, key, short(w[key])))
				continue
			}
			jsonDiffs(path+"."+key, w[key], g[key], out)
		}
		for _, key := range sortedKeys(g) {
			if _, ok := w[key]; !ok {
				*out = append(*out, fmt.Sprintf("%s.%s: added (%s)", path, key, short(g[key])))
			}
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			*out = append(*out, fmt.Sprintf("%s: was %s, now %s", path, short(want), short(got)))
			return
		}
		for i := range w {
			jsonDiffs(fmt.Sprintf("%s[%d]", path, i), w[i], g[i], out)
		}
	default:
		if fmt.Sprintf("%T %v", want, want) != fmt.Sprintf("%T %v", got, got) {
			*out = append(*out, fmt.Sprintf("%s: was %s, now %s", path, short(want), short(got)))
		}
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func short(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	if len(data) > 80 {
		return string(data[:77]) + "..."
	}
	return string(data)
}

func diffJSON(want, got []byte) ([]string, error) {
	a, err := decodeAny(want)
	if err != nil {
		return nil, err
	}
	b, err := decodeAny(got)
	if err != nil {
		return nil, err
	}
	var diffs []string
	jsonDiffs("$", a, b, &diffs)
	return diffs, nil
}

// stateKind is the value type a tracker's state uses in the Go bot.
type stateKind struct {
	name string
	// rewrite loads the state and saves it unchanged.
	rewrite func(ctx context.Context, db *store.DB, tracker string) error
	// set loads the state, sets each key to its JSON value decoded as the
	// value type, and saves it with alerts in one transaction.
	set func(ctx context.Context, db *store.DB, tracker string, values []compatValue, alerts []store.Alert) error
	// get loads the state and returns a key's value, decoded as the value
	// type and encoded again, and the state's keys in order.
	get func(ctx context.Context, db *store.DB, tracker, key string) (json.RawMessage, []string, error)
	// decode loads the state and decodes every value as the value type.
	decode func(ctx context.Context, db *store.DB, tracker string) (int, error)
}

type compatValue struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

func kindOf[V any](name string) stateKind {
	return stateKind{
		name: name,
		rewrite: func(ctx context.Context, db *store.DB, tracker string) error {
			state, err := store.NewState[V](ctx, db, tracker)
			if err != nil {
				return err
			}
			return state.Replace(ctx, state.Data(), nil)
		},
		set: func(ctx context.Context, db *store.DB, tracker string, values []compatValue, alerts []store.Alert) error {
			state, err := store.NewState[V](ctx, db, tracker)
			if err != nil {
				return err
			}
			data := state.Data().Clone()
			for _, pair := range values {
				var value V
				if err := json.Unmarshal(pair.Value, &value); err != nil {
					return fmt.Errorf("decode %s[%s]: %w", tracker, pair.Key, err)
				}
				data.Set(pair.Key, value)
			}
			return state.Replace(ctx, data, alerts)
		},
		get: func(ctx context.Context, db *store.DB, tracker, key string) (json.RawMessage, []string, error) {
			state, err := store.NewState[V](ctx, db, tracker)
			if err != nil {
				return nil, nil, err
			}
			value, ok := state.Get(key)
			if !ok {
				return nil, state.Data().Keys(), fmt.Errorf("%s has no key %q", tracker, key)
			}
			encoded, err := store.EncodePythonJSON(value, 0)
			return encoded, state.Data().Keys(), err
		},
		decode: func(ctx context.Context, db *store.DB, tracker string) (int, error) {
			state, err := store.NewState[V](ctx, db, tracker)
			if err != nil {
				return 0, err
			}
			return state.Len(), nil
		},
	}
}

// kindFor returns the value type that the tracker's Go code loads its state
// with.
func kindFor(tracker string) stateKind {
	switch tracker {
	case ranktracker.StateName:
		return kindOf[ranktracker.PlayerRank]("ranktracker.PlayerRank")
	case ranktracker.WatchListName:
		return kindOf[ranktracker.WatchEntry]("ranktracker.WatchEntry")
	case loggercmd.NoticeTracker:
		return kindOf[bool]("bool")
	}
	return kindOf[json.RawMessage]("json.RawMessage")
}

type offlinePlayers struct{}

func (offlinePlayers) Get(context.Context, string) (*mojang.Player, error) {
	return nil, errors.New("offline")
}

func (offlinePlayers) Bulk(context.Context, []string) (map[string]*mojang.Player, error) {
	return nil, errors.New("offline")
}

type offlineRanks struct{}

func (offlineRanks) Rankname(context.Context, string) (string, error) {
	return "", errors.New("offline")
}

type noPOI struct{}

func (noPOI) Contains(string) bool { return false }

type noUploads struct{}

func (noUploads) Append(bson.D) error         { return nil }
func (noUploads) Flush(context.Context) error { return nil }
func (noUploads) Close(context.Context) error { return nil }

// offlineHTTP is a client whose API URL refuses connections. New never
// calls it.
func offlineHTTP(t *testing.T, logger *slog.Logger) *httpx.Client {
	client := httpx.New("http://127.0.0.1:9", logger)
	t.Cleanup(client.Close)
	return client
}

// cachedCatalog loads items.json the way Catalog.Load reads its cache.
func cachedCatalog(t *testing.T, dir string, client *httpx.Client, logger *slog.Logger) *catalog.Catalog {
	t.Helper()
	document, err := store.ReadJSON(filepath.Join(dir, compatItems))
	if err != nil {
		t.Fatal(err)
	}
	data, err := document.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	items, err := catalog.ValidateItems(data)
	if err != nil {
		t.Fatalf("validate %s: %v", compatItems, err)
	}
	cat := catalog.New(client, logger)
	if err := cat.Initialize(items); err != nil {
		t.Fatal(err)
	}
	return cat
}

// loadedTrackers are the trackers built from the copy.
type loadedTrackers struct {
	auction *auctionhouse.Tracker
	ranks   *ranktracker.Ranks
}

// newEveryTracker builds every tracker and the logger cog with its own
// New, which loads its saved state. auctionNow is the clock the auction
// tracker checks its cursors against.
func newEveryTracker(ctx context.Context, t *testing.T, db *store.DB, cat *catalog.Catalog, client *httpx.Client,
	logger *slog.Logger, auctionNow time.Time, report *compatReport,
) loadedTrackers {
	t.Helper()
	subs := &subscriptions.Subscriptions{}
	var loaded loadedTrackers
	check := func(name string, err error) {
		if err != nil {
			t.Errorf("%s New failed: %v", name, err)
			return
		}
		report.add("  %-26s New ok", name)
	}
	_, err := alpha.New(ctx, alpha.Deps{DB: db, Subscriptions: subs, Logger: logger})
	check("alpha", err)
	loaded.auction, err = auctionhouse.New(ctx, auctionhouse.Deps{
		DB: db, HTTP: client, Catalog: cat, Players: offlinePlayers{}, Ranks: offlineRanks{}, POI: noPOI{},
		ActiveUploads: noUploads{}, EndedUploads: noUploads{}, Logger: logger,
		Now: func() time.Time { return auctionNow },
	})
	check("auctionhouse", err)
	_, err = firesale.New(ctx, firesale.Deps{DB: db, HTTP: client, Catalog: cat, Uploads: noUploads{}, Subscriptions: subs, Logger: logger})
	check("firesale", err)
	_, err = job.New(ctx, job.Deps{DB: db, HTTP: client, Subscriptions: subs, Logger: logger})
	check("job", err)
	_, err = motd.New(ctx, motd.Deps{DB: db, HTTP: client, Subscriptions: subs, Logger: logger})
	check("motd", err)
	loaded.ranks = ranktracker.NewRanks(client, logger)
	_, err = ranktracker.New(ctx, ranktracker.Deps{DB: db, Ranks: loaded.ranks, Players: offlinePlayers{}, Subscriptions: subs, Logger: logger})
	check("ranktracker (ranks, rankwatchlist)", err)
	_, err = version.New(ctx, version.Deps{DB: db, HTTP: client, Subscriptions: subs, Logger: logger})
	check("version", err)
	_, err = zone.New(ctx, zone.Deps{DB: db, HTTP: client, Subscriptions: subs, Logger: logger})
	check("zone", err)
	_, err = loggercmd.New(ctx, loggercmd.Deps{DB: db, Logger: logger})
	check("logger (dmnotices)", err)
	return loaded
}

// savedCursors reads the auction cursors from the raw state row.
func savedCursors(t *testing.T, path string) (active, ended int64, newest time.Time) {
	t.Helper()
	document, ok := rawState(t, path, auctionhouse.StateName)
	if !ok {
		return 0, 0, time.Now()
	}
	var cursors map[string]int64
	if err := json.Unmarshal([]byte(document), &cursors); err != nil {
		t.Fatalf("decode the auction cursors: %v", err)
	}
	active, ended = cursors["active"], cursors["ended"]
	return active, ended, time.UnixMilli(max(active, ended))
}

// decodeTrackerValues reads every saved value the way each tracker's poll
// reads it, so a value a tracker cannot use fails here instead of in the
// first poll after the switch.
func decodeTrackerValues(ctx context.Context, t *testing.T, db *store.DB, report *compatReport) {
	t.Helper()
	load := func(tracker string) *store.State[json.RawMessage] {
		state, err := store.NewState[json.RawMessage](ctx, db, tracker)
		if err != nil {
			t.Fatalf("load %s: %v", tracker, err)
		}
		return state
	}
	jobs := load(job.StateName)
	for key, raw := range jobs.Data().All() {
		var value job.Job
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Errorf("jobs[%s] does not decode as a job: %v", key, err)
		}
	}
	report.add("  jobs: %d values decode as job.Job", jobs.Len())
	sales := load(firesale.StateName)
	for key, raw := range sales.Data().All() {
		var sale firesale.Sale
		if err := json.Unmarshal(raw, &sale); err != nil {
			t.Errorf("firesales[%s] does not decode as a sale: %v", key, err)
		}
	}
	report.add("  firesales: %d values decode as firesale.Sale", sales.Len())
	for _, tracker := range []string{motd.StateName, zone.StateName} {
		state := load(tracker)
		raw, ok := state.Get(tracker)
		if !ok {
			report.add("  %s: no %q key", tracker, tracker)
			continue
		}
		var lines []string
		if err := json.Unmarshal(raw, &lines); err != nil {
			t.Errorf("%s[%s] is not a list of text: %v", tracker, tracker, err)
		}
		report.add("  %s: %q holds %d strings", tracker, tracker, len(lines))
	}
	versions := load(version.StateName)
	if raw, ok := versions.Get(version.StateName); ok {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			t.Errorf("version[version] is not text: %v", err)
		}
		report.add("  version: %q", text)
	}
	status := load(alpha.StateName)
	report.add("  alpha: keys %q", status.Data().Keys())
}

// TestCompatCatalogLoadsItems checks the catalog falls back to the copied
// items.json when both item APIs fail, and that Go writes items.json byte
// for byte as Python did.
func TestCompatCatalogLoadsItems(t *testing.T) {
	dir := compatCopy(t)
	report := newCompatReport(t)
	logger, logs := newCompatLogger()
	ctx := t.Context()

	original, err := os.ReadFile(filepath.Join(dir, compatItems))
	if err != nil {
		t.Fatal(err)
	}
	direct, err := catalog.ValidateItems(original)
	if err != nil {
		t.Fatalf("validate %s: %v", compatItems, err)
	}

	// The RagingEnby API answers 404. The Hypixel fallback goes through a
	// proxy that refuses it, so the test never reaches the internet.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer api.Close()
	var proxyMu sync.Mutex
	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyMu.Lock()
		proxied = append(proxied, r.Method+" "+r.Host)
		proxyMu.Unlock()
		http.Error(w, "offline", http.StatusForbidden)
	}))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")

	client := httpx.New(api.URL, logger)
	defer client.Close()
	cat := catalog.New(client, logger)
	started := time.Now()
	if err := cat.Load(ctx, dir); err != nil {
		t.Fatalf("Load: %v", err)
	}
	proxyMu.Lock()
	reached := slices.Clone(proxied)
	proxyMu.Unlock()
	if len(reached) == 0 {
		t.Fatal("the Hypixel fallback did not go through the test proxy, so it may have used the network")
	}
	report.add("Catalog.Load took %s, fallback requests through the refusing proxy: %q", time.Since(started).Round(time.Millisecond), reached)
	usedCache := false
	for _, line := range logs.notable() {
		if strings.Contains(line, "Both item APIs are unavailable") {
			usedCache = true
		}
	}
	if !usedCache {
		t.Error("Load did not log that it used items.json")
	}

	items := cat.Items()
	if len(items) != len(direct) {
		t.Fatalf("Load kept %d items, items.json has %d", len(items), len(direct))
	}
	for i := range items {
		if items[i].ID != direct[i].ID {
			t.Fatalf("item %d is %s, items.json has %s", i, items[i].ID, direct[i].ID)
		}
	}
	named := 0
	for _, item := range items {
		if _, err := cat.Name(item.ID); err == nil {
			named++
		}
	}
	report.add("items.json: %d items, %d with a name, %d mementos, first %s, last %s",
		len(items), named, len(cat.Mementos()), items[0].ID, items[len(items)-1].ID)
	after, err := os.ReadFile(filepath.Join(dir, compatItems))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Error("loading from the cache changed items.json")
	}

	// After a successful API fetch, Go writes items.json from the items it
	// decoded. Writing the same items must give Python's bytes.
	goPath := filepath.Join(t.TempDir(), compatItems)
	document := struct {
		Items []types.SkyblockItem `json:"items"`
	}{Items: items}
	if err := store.WriteJSON(ctx, goPath, document, 2); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(goPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(written, original) {
		report.add("Go rewrite of items.json: byte-identical (%d bytes)", len(written))
	} else {
		match, where := compareJSON(original, written)
		report.save("items.go.json", written)
		t.Errorf("Go rewrite of items.json is %s: %s", match, where)
	}

	t.Run("python reads the Go items.json", func(t *testing.T) {
		python := compatPythonEnvironment(t)
		var result struct {
			Count int      `json:"count"`
			IDs   []string `json:"ids"`
		}
		if err := json.Unmarshal(python.run(ctx, t, "items", goPath), &result); err != nil {
			t.Fatal(err)
		}
		if result.Count != len(items) {
			t.Fatalf("Python read %d items, Go wrote %d", result.Count, len(items))
		}
		for i, id := range result.IDs {
			if id != items[i].ID {
				t.Fatalf("Python item %d is %s, Go wrote %s", i, id, items[i].ID)
			}
		}
		report.add("Python validate_items(read_json(Go items.json)): %d items, same ids in the same order", result.Count)
	})
}

// TestCompatTrackersLoadSavedState opens the copy like the Go bot does and
// builds every tracker from it. Nothing may change in the database.
func TestCompatTrackersLoadSavedState(t *testing.T) {
	dir := compatCopy(t)
	report := newCompatReport(t)
	logger, logs := newCompatLogger()
	ctx := t.Context()
	path := filepath.Join(dir, compatDatabase)
	before := readCounts(t, path)
	report.add("before: %s", before)
	for _, tracker := range slices.Sorted(maps.Keys(before.States)) {
		document, _ := rawState(t, path, tracker)
		report.add("  state %-14s %7d bytes", tracker, len(document))
	}
	for tracker := range before.States {
		if !slices.Contains(compatTrackers, tracker) {
			t.Errorf("the copy has a state row the Go bot does not know: %s", tracker)
		}
	}
	migrated, err := filepath.Glob(filepath.Join(dir, "*"+store.LegacySuffix))
	if err != nil {
		t.Fatal(err)
	}

	// The bot passes the storage folder as the legacy folder.
	db, err := store.Open(ctx, path, dir, logger)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	client := offlineHTTP(t, logger)
	cat := cachedCatalog(t, dir, client, logger)
	active, ended, newest := savedCursors(t, path)
	loaded := newEveryTracker(ctx, t, db, cat, client, logger, newest, report)

	gotActive, gotEnded := loaded.auction.Cursors()
	if gotActive != active || gotEnded != ended {
		t.Errorf("auction cursors are %d and %d, saved %d and %d", gotActive, gotEnded, active, ended)
	}
	report.add("  auctions: cursors active %d, ended %d (as saved)", gotActive, gotEnded)
	poi := loaded.ranks.POIUUIDs()
	ranks, err := store.NewState[ranktracker.PlayerRank](ctx, db, ranktracker.StateName)
	if err != nil {
		t.Fatal(err)
	}
	if len(poi) != ranks.Len() {
		t.Errorf("the rank tracker added %d players of interest, ranks has %d", len(poi), ranks.Len())
	}
	report.add("  ranks: %d players decode as ranktracker.PlayerRank, all added to the players of interest", ranks.Len())
	decodeTrackerValues(ctx, t, db, report)
	for _, tracker := range slices.Clone(compatTrackers) {
		kind := kindFor(tracker)
		count, err := kind.decode(ctx, db, tracker)
		if err != nil {
			t.Errorf("%s does not decode as %s: %v", tracker, kind.name, err)
			continue
		}
		_, exists := before.States[tracker]
		report.add("  %-14s %6d keys as %s (row exists: %t)", tracker, count, kind.name, exists)
	}
	for _, line := range logs.notable() {
		report.add("  log: %s", line)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	after := readCounts(t, path)
	report.add("after:  %s", after)
	if after.UserVersion != before.UserVersion || after.Outbox != before.Outbox || after.Pending != before.Pending ||
		after.Sent != before.Sent || after.Dead != before.Dead || after.MaxID != before.MaxID {
		t.Errorf("the outbox changed: before %s, after %s", before, after)
	}
	for tracker, sum := range before.States {
		if after.States[tracker] != sum {
			t.Errorf("loading changed the %s state row", tracker)
		}
	}
	if len(after.States) != len(before.States) {
		t.Errorf("loading changed the number of state rows from %d to %d", len(before.States), len(after.States))
	}
	stillMigrated, err := filepath.Glob(filepath.Join(dir, "*"+store.LegacySuffix))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(migrated, stillMigrated) {
		t.Errorf("the .migrated files changed: %q, now %q", migrated, stillMigrated)
	}
	for _, name := range store.LegacyStateFiles {
		if _, err := os.Stat(filepath.Join(dir, name+".json")); err == nil {
			t.Errorf("Open recreated %s.json", name)
		}
	}
}

// TestCompatGoRewritesPythonStateUnchanged loads each state row Python
// wrote and saves it again unchanged, with each tracker's value type. Then
// it encodes each value the way each tracker's poll encodes a value it
// saves. Values and key order must not change.
func TestCompatGoRewritesPythonStateUnchanged(t *testing.T) {
	dir := compatCopy(t)
	report := newCompatReport(t)
	logger, _ := newCompatLogger()
	ctx := t.Context()
	path := filepath.Join(dir, compatDatabase)
	before := readCounts(t, path)
	report.add("before: %s", before)

	db, err := store.Open(ctx, path, dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rewriteRows(ctx, t, db, path, report, "copy")

	// The values each poll writes, encoded by the tracker's own encoder and
	// then by the state save, which escapes non-ASCII text like Python.
	reencode := func(tracker string, encode func(raw json.RawMessage) ([]byte, error)) {
		document, ok := rawState(t, path, tracker)
		if !ok {
			return
		}
		data := store.NewMap[json.RawMessage](0)
		if err := data.UnmarshalJSON([]byte(document)); err != nil {
			t.Fatal(err)
		}
		counts := map[jsonMatch]int{}
		for key, raw := range data.All() {
			encoded, err := encode(raw)
			if err == nil {
				encoded, err = store.EncodePythonJSON(json.RawMessage(encoded), 0)
			}
			if err != nil {
				t.Errorf("%s[%s]: %v", tracker, key, err)
				continue
			}
			match, where := compareJSON(raw, encoded)
			counts[match]++
			if match != sameBytes {
				report.add("  %s[%s] poll encoder: %s: %s", tracker, key, match, where)
			}
			if match == different {
				t.Errorf("%s[%s]: the poll encoder changed the value", tracker, key)
			}
		}
		report.add("  %-10s poll encoder: %d byte-identical, %d escape-only, %d different",
			tracker, counts[sameBytes], counts[sameTokens], counts[different])
	}
	reencode(job.StateName, func(raw json.RawMessage) ([]byte, error) {
		var value job.Job
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		return json.Marshal(value)
	})
	for _, tracker := range []string{zone.StateName, motd.StateName} {
		reencode(tracker, func(raw json.RawMessage) ([]byte, error) {
			var lines []string
			if err := json.Unmarshal(raw, &lines); err != nil {
				return nil, err
			}
			return json.Marshal(lines)
		})
	}
	reencode(version.StateName, func(raw json.RawMessage) ([]byte, error) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
		return json.Marshal(text)
	})
	reencode(firesale.StateName, func(raw json.RawMessage) ([]byte, error) {
		var sale firesale.Sale
		if err := json.Unmarshal(raw, &sale); err != nil {
			return nil, err
		}
		return sale.MarshalJSON()
	})
	reencode(auctionhouse.StateName, func(raw json.RawMessage) ([]byte, error) {
		cursor, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return nil, err
		}
		return []byte(strconv.FormatInt(cursor, 10)), nil
	})

	after := readCounts(t, path)
	report.add("after:  %s", after)
	if after.Outbox != before.Outbox || after.Pending != before.Pending || len(after.States) != len(before.States) {
		t.Errorf("rewriting changed the row counts: before %s, after %s", before, after)
	}
}

// rewriteRows saves each existing state row again, unchanged, with the
// tracker's value type, and compares the new text with the old.
func rewriteRows(ctx context.Context, t *testing.T, db *store.DB, path string, report *compatReport, label string) {
	t.Helper()
	for _, tracker := range slices.Clone(compatTrackers) {
		python, ok := rawState(t, path, tracker)
		if !ok {
			report.add("  %-14s no row", tracker)
			continue
		}
		kind := kindFor(tracker)
		if err := kind.rewrite(ctx, db, tracker); err != nil {
			t.Errorf("rewrite %s: %v", tracker, err)
			continue
		}
		golang, _ := rawState(t, path, tracker)
		match, where := compareJSON([]byte(python), []byte(golang))
		report.add("  %-14s %7d -> %7d bytes as %-24s %s", tracker, len(python), len(golang), kind.name, match)
		if match != sameBytes {
			report.add("    %s", where)
			report.save(label+"."+tracker+".python.json", []byte(python))
			report.save(label+"."+tracker+".go.json", []byte(golang))
		}
		if match == different {
			t.Errorf("Go changed a value or the key order of %s", tracker)
		}
	}
}

// compatChange is one tracker's writes in the round trip.
type compatChange struct {
	Tracker string        `json:"tracker"`
	Values  []compatValue `json:"values"`
	Alerts  []compatAlert `json:"alerts"`
}

type compatAlert struct {
	ChannelID int64   `json:"channel_id"`
	ThreadID  *int64  `json:"thread_id"`
	Content   *string `json:"content"`
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// goChanges returns the values Go saves for each tracker, encoded the way
// each tracker's poll or command encodes them, and the alerts it saves with
// them, built by each tracker's embed builder.
func goChanges(t *testing.T, cat *catalog.Catalog) map[string]struct {
	values []compatValue
	alerts []store.Alert
} {
	t.Helper()
	text := "Go §b<&> ✓"
	ping := "<@&1234567890123456789> Go ✓"
	itemID := cat.Items()[0].ID
	status, err := alpha.FlattenStatus(json.RawMessage(`{"version":{"name":"Requires MC 26.3","protocol":48},` +
		`"players":{"max":0,"online":0},"description":"  §c§lAlpha <&> ✓\n  §ewww.hypixel.net/alpha"}`))
	if err != nil {
		t.Fatal(err)
	}
	var statusValues []compatValue
	for key, value := range status.All() {
		statusValues = append(statusValues, compatValue{Key: key, Value: value})
	}
	oldStatus := store.NewMap[json.RawMessage](0)
	oldStatus.Set(alpha.KeyVersion, json.RawMessage(`"Requires MC 26.2"`))
	sale := store.NewMap[json.RawMessage](0)
	for _, pair := range [][2]string{{"item_id", strconv.Quote(itemID)}, {"start", "1796944390508"}, {"end", "1797030790508"}, {"amount", "250"}, {"price", "650"}} {
		sale.Set(pair[0], json.RawMessage(pair[1]))
	}
	saleJSON, err := sale.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	saleEmbed, err := firesale.FireSaleEmbed(cat, itemID, sale)
	if err != nil {
		t.Fatal(err)
	}
	newJob := job.Job{
		Title:          "Compat & <Go> Developer - Minecraft Project",
		ListingID:      987,
		Qualifications: []string{"Go ✓", "R&D"},
		WeCanOffer:     []string{"Remote <work>"},
	}
	motdLines := []string{"§f   §aHypixel Network §c[1.8/26.5]", "§f   §c§lGO <&> SALE"}
	entry := ranktracker.NewWatchEntry("Compat_Go", 123456789012345678)
	scanned := entry.WithRankName("staff")
	uuid := "00000000000000000000000000000001"
	rank := ranktracker.PlayerRank{Rank: "youtuber", Name: "Compat_Go"}
	generic := func(tracker string) *discordgo.MessageEmbed {
		return embeds.MakeError("Compat "+tracker, text)
	}
	type change = struct {
		values []compatValue
		alerts []store.Alert
	}
	one := func(i int, embed *discordgo.MessageEmbed) []store.Alert {
		channel := int64(1300000000000000000 + i)
		switch i % 3 {
		case 0:
			return []store.Alert{embeds.MakeAlert(channel, nil, 0, embed)}
		case 1:
			return []store.Alert{embeds.MakeAlert(channel, &ping, 0, embed)}
		default:
			empty := ""
			return []store.Alert{embeds.MakeAlert(channel, &empty, channel+1, embed)}
		}
	}
	return map[string]change{
		alpha.StateName:         {statusValues, one(0, alpha.StatusEmbed(oldStatus, status))},
		auctionhouse.StateName:  {[]compatValue{{"active", json.RawMessage("1796944390999")}, {"ended", json.RawMessage("1796944390888")}}, one(1, generic("auctions"))},
		loggercmd.NoticeTracker: {[]compatValue{{"123456789012345678", json.RawMessage("true")}}, one(2, generic("dmnotices"))},
		firesale.StateName:      {[]compatValue{{itemID, saleJSON}}, one(3, saleEmbed)},
		job.StateName:           {[]compatValue{{"987", mustJSON(t, newJob)}}, one(4, job.JobEmbed(newJob, true))},
		motd.StateName:          {[]compatValue{{motd.StateName, mustJSON(t, motdLines)}}, one(5, motd.MOTDEmbed(motdLines[:1], motdLines))},
		ranktracker.StateName:   {[]compatValue{{uuid, mustJSON(t, rank)}}, one(6, ranktracker.MakeEmbed(uuid, rank.Name, rank.Rank, "Compat rank"))},
		ranktracker.WatchListName: {[]compatValue{
			{"00000000000000000000000000000002", mustJSON(t, entry)},
			{"00000000000000000000000000000003", mustJSON(t, scanned)},
		}, one(7, generic("rankwatchlist"))},
		version.StateName: {[]compatValue{{version.StateName, mustJSON(t, "0.28.0.7 <&>")}}, one(8, version.VersionEmbed("0.28.0.6", "0.28.0.7"))},
		zone.StateName:    {[]compatValue{{zone.StateName, mustJSON(t, []string{"duel_zone", "compat_zone", "b & <c>"})}}, one(9, zone.ZoneEmbed([]string{"compat_zone"}))},
	}
}

// pythonChanges are the values the Python side writes, as the Python bot
// would save them.
func pythonChanges(t *testing.T) []compatChange {
	t.Helper()
	thread := int64(1400000000000000099)
	ping := "<@&1234567890123456789> Python ✓"
	alerts := func(i int) []compatAlert {
		channel := int64(1400000000000000000 + i)
		switch i % 3 {
		case 0:
			return []compatAlert{{ChannelID: channel}}
		case 1:
			return []compatAlert{{ChannelID: channel, Content: &ping}}
		default:
			return []compatAlert{{ChannelID: channel, ThreadID: &thread, Content: &ping}}
		}
	}
	raw := func(text string) json.RawMessage { return json.RawMessage(text) }
	return []compatChange{
		{alpha.StateName, []compatValue{{"MOTD", raw(`"§c Python <&> ✓"`)}, {"Max Players", raw("100")}}, alerts(0)},
		{auctionhouse.StateName, []compatValue{{"active", raw("1796944391999")}}, alerts(1)},
		{loggercmd.NoticeTracker, []compatValue{{"123456789012345679", raw("true")}}, alerts(2)},
		{firesale.StateName, []compatValue{{"PY_ITEM", raw(`{"item_id":"PY_ITEM","start":1796944390508,"end":1797030790508,"amount":5,"price":100}`)}}, alerts(3)},
		{job.StateName, []compatValue{{"986", raw(`{"title":"Python & <Py> Dev - Minecraft Project","listingId":986,` +
			`"qualifications":["Py ✓"],"responsibilities":["Ship & test"],"weCanOffer":[]}`)}}, alerts(4)},
		{motd.StateName, []compatValue{{motd.StateName, raw(`["§a Python", "§c <&>"]`)}}, alerts(5)},
		{ranktracker.StateName, []compatValue{{"00000000000000000000000000000004", raw(`{"rank":"gm","name":"Compat_Py"}`)}}, alerts(6)},
		{ranktracker.WatchListName, []compatValue{
			{"00000000000000000000000000000005", raw(`{"rankname":null,"name":"Compat_Py","added_by":123456789012345679}`)},
			{"00000000000000000000000000000006", raw(`"admin"`)},
			{"00000000000000000000000000000007", raw(`{"rankname":"mod","name":"Compat_Py2","added_by":1}`)},
		}, alerts(7)},
		{version.StateName, []compatValue{{version.StateName, raw(`"0.28.0.8"`)}}, alerts(8)},
		{zone.StateName, []compatValue{{zone.StateName, raw(`["duel_zone", "python & zone"]`)}}, alerts(9)},
	}
}

// TestCompatRoundTripWithPython has Go write state and alerts that the
// Python storage module reads back, then has Python write state and alerts
// that Go reads back.
func TestCompatRoundTripWithPython(t *testing.T) {
	dir := compatCopy(t)
	python := compatPythonEnvironment(t)
	report := newCompatReport(t)
	logger, logs := newCompatLogger()
	ctx := t.Context()
	path := filepath.Join(dir, compatDatabase)
	before := readCounts(t, path)
	report.add("before:              %s", before)

	client := offlineHTTP(t, logger)
	cat := cachedCatalog(t, dir, client, logger)
	changes := goChanges(t, cat)

	// Go writes.
	db, err := store.Open(ctx, path, dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	trackers := slices.Clone(compatTrackers)
	var goAlerts []store.Alert
	goDocs := map[string]string{}
	for _, tracker := range trackers {
		change := changes[tracker]
		if err := kindFor(tracker).set(ctx, db, tracker, change.values, change.alerts); err != nil {
			t.Fatalf("Go save %s: %v", tracker, err)
		}
		goAlerts = append(goAlerts, change.alerts...)
		goDocs[tracker], _ = rawState(t, path, tracker)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	afterGo := readCounts(t, path)
	report.add("after Go writes:     %s", afterGo)
	newRows := 0
	for _, tracker := range trackers {
		if _, ok := before.States[tracker]; !ok {
			newRows++
		}
	}
	if len(afterGo.States) != len(before.States)+newRows || afterGo.Pending != before.Pending+len(goAlerts) ||
		afterGo.Outbox != before.Outbox+len(goAlerts) {
		t.Fatalf("expected %d new state rows and %d new pending alerts: before %s, after %s",
			newRows, len(goAlerts), before, afterGo)
	}

	// Python reads what Go wrote.
	read := python.read(ctx, t, path)
	report.add("Python reads the Go state:")
	for _, tracker := range trackers {
		state, ok := read.States[tracker]
		if !ok || !state.Exists {
			t.Errorf("Python does not see the %s state", tracker)
			continue
		}
		match, where := compareJSON([]byte(state.JSON), []byte(goDocs[tracker]))
		report.add("  %-14s Python json.dumps(load_state()) vs Go row: %s", tracker, match)
		if match != sameBytes {
			report.add("    %s", where)
		}
		if match == different {
			t.Errorf("Python reads different %s values than Go wrote", tracker)
		}
		goKeys, err := rowKeys(goDocs[tracker])
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(goKeys, state.Keys) {
			t.Errorf("Python reads the %s keys in another order", tracker)
		}
	}
	for _, problem := range read.Problems {
		t.Errorf("Python cannot use a Go value: %s", problem)
	}
	if len(read.Due) != before.Pending+len(goAlerts) {
		t.Fatalf("Python sees %d pending alerts, want %d", len(read.Due), before.Pending+len(goAlerts))
	}
	report.add("Python reads the %d Go alerts:", len(goAlerts))
	disnakeDiffs := map[string]int{}
	for i, alert := range goAlerts {
		got := read.Due[before.Pending+i]
		var threadID int64
		if got.ThreadID != nil {
			threadID = *got.ThreadID
		}
		if got.ChannelID != alert.ChannelID || threadID != alert.ThreadID || !equalContent(got.Content, alert.Content) || got.Attempts != 0 {
			t.Errorf("alert %d: Python reads channel %d thread %d content %v, Go wrote channel %d thread %d content %v",
				i, got.ChannelID, threadID, got.Content, alert.ChannelID, alert.ThreadID, alert.Content)
		}
		payload, err := alert.Payload()
		if err != nil {
			t.Fatal(err)
		}
		var written struct {
			Embeds []json.RawMessage `json:"embeds"`
		}
		if err := json.Unmarshal(payload, &written); err != nil {
			t.Fatal(err)
		}
		if len(got.Embeds) != len(written.Embeds) {
			t.Fatalf("alert %d: Python reads %d embeds, Go wrote %d", i, len(got.Embeds), len(written.Embeds))
		}
		for j := range written.Embeds {
			diffs, err := diffJSON(written.Embeds[j], got.Embeds[j])
			if err != nil {
				t.Fatal(err)
			}
			for _, diff := range diffs {
				t.Errorf("alert %d embed %d: Python reads a different value: %s", i, j, diff)
			}
			// What Python would send: disnake.Embed.from_dict(embed).
			diffs, err = diffJSON(written.Embeds[j], got.Disnake[j])
			if err != nil {
				t.Fatal(err)
			}
			for _, diff := range diffs {
				disnakeDiffs[diffPattern(diff)]++
			}
		}
	}
	report.add("  channel, thread, content, and embeds read back equal for all %d", len(goAlerts))
	if len(disnakeDiffs) == 0 {
		report.add("  disnake.Embed.from_dict(embed).to_dict() keeps every Go embed unchanged")
	}
	for _, pattern := range slices.Sorted(maps.Keys(disnakeDiffs)) {
		report.add("  disnake.Embed.from_dict changes Go embeds: %s (%d times)", pattern, disnakeDiffs[pattern])
	}

	// Python writes.
	pyChanges := pythonChanges(t)
	specPath := filepath.Join(t.TempDir(), "spec.json")
	spec, err := json.Marshal(pyChanges)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specPath, spec, 0o600); err != nil {
		t.Fatal(err)
	}
	var written struct {
		Embeds map[string]json.RawMessage `json:"embeds"`
	}
	if err := json.Unmarshal(python.run(ctx, t, "write", path, specPath), &written); err != nil {
		t.Fatal(err)
	}
	pyAlerts := 0
	for _, change := range pyChanges {
		pyAlerts += len(change.Alerts)
	}
	afterPython := readCounts(t, path)
	report.add("after Python writes: %s", afterPython)
	if afterPython.Pending != afterGo.Pending+pyAlerts || len(afterPython.States) != len(afterGo.States) {
		t.Fatalf("expected %d more pending alerts and no new state rows: before %s, after %s", pyAlerts, afterGo, afterPython)
	}
	pythonDocs := map[string]string{}
	for _, tracker := range trackers {
		pythonDocs[tracker], _ = rawState(t, path, tracker)
	}

	// Go reads what Python wrote.
	db, err = store.Open(ctx, path, dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	report.add("Go builds every tracker from the Python state:")
	_, _, newest := savedCursors(t, path)
	loaded := newEveryTracker(ctx, t, db, cat, client, logger, newest, report)
	if active, _ := loaded.auction.Cursors(); active != 1796944391999 {
		t.Errorf("the auction tracker loaded active cursor %d, Python saved 1796944391999", active)
	}
	decodeTrackerValues(ctx, t, db, report)
	report.add("Go reads the Python values:")
	for _, change := range pyChanges {
		kind := kindFor(change.Tracker)
		var keys []string
		overwritten := map[string]bool{}
		for _, pair := range change.Values {
			overwritten[pair.Key] = true
			got, stateKeys, err := kind.get(ctx, db, change.Tracker, pair.Key)
			if err != nil {
				t.Errorf("Go cannot read %s[%s]: %v", change.Tracker, pair.Key, err)
				continue
			}
			keys = stateKeys
			match, where := compareJSON(pair.Value, got)
			report.add("  %-14s [%s] as %s: %s", change.Tracker, pair.Key, kind.name, match)
			if match == different {
				t.Errorf("Go reads %s[%s] differently: %s", change.Tracker, pair.Key, where)
			}
		}
		if goChange, ok := changes[change.Tracker]; ok {
			for _, pair := range goChange.values {
				if overwritten[pair.Key] {
					continue
				}
				got, _, err := kind.get(ctx, db, change.Tracker, pair.Key)
				if err != nil {
					t.Errorf("the Go value %s[%s] is gone after the Python write: %v", change.Tracker, pair.Key, err)
					continue
				}
				if match, where := compareJSON(pair.Value, got); match == different {
					t.Errorf("the Go value %s[%s] changed after the Python write: %s", change.Tracker, pair.Key, where)
				}
			}
		}
		pythonKeys, err := rowKeys(pythonDocs[change.Tracker])
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(keys, pythonKeys) {
			t.Errorf("Go reads the %s keys in another order", change.Tracker)
		}
	}

	due, err := db.DueAlerts(ctx, math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != afterPython.Pending {
		t.Fatalf("Go sees %d pending alerts, want %d", len(due), afterPython.Pending)
	}
	report.add("Go reads the %d Python alerts the way the outbox sends them:", pyAlerts)
	outboxDiffs := map[string]int{}
	index := len(due) - pyAlerts
	for _, change := range pyChanges {
		for _, alert := range change.Alerts {
			got := due[index]
			index++
			var threadID int64
			if alert.ThreadID != nil {
				threadID = *alert.ThreadID
			}
			if got.ChannelID != alert.ChannelID || got.ThreadID != threadID || !equalContent(got.Content, alert.Content) {
				t.Errorf("alert %d: Go reads channel %d thread %d, Python wrote channel %d thread %d",
					got.ID, got.ChannelID, got.ThreadID, alert.ChannelID, threadID)
			}
			if len(got.Embeds) != 1 {
				t.Errorf("alert %d: Go reads %d embeds, Python wrote 1", got.ID, len(got.Embeds))
				continue
			}
			var embed *discordgo.MessageEmbed
			if err := json.Unmarshal(got.Embeds[0], &embed); err != nil || embed == nil {
				t.Errorf("alert %d: the outbox cannot decode the Python embed: %v", got.ID, err)
				continue
			}
			sent, err := json.Marshal(embed)
			if err != nil {
				t.Fatal(err)
			}
			diffs, err := diffJSON(written.Embeds[change.Tracker], sent)
			if err != nil {
				t.Fatal(err)
			}
			for _, diff := range diffs {
				outboxDiffs[diffPattern(diff)]++
			}
		}
	}
	if len(outboxDiffs) == 0 {
		report.add("  every Python embed decodes into discordgo.MessageEmbed and encodes back unchanged")
	}
	for _, pattern := range slices.Sorted(maps.Keys(outboxDiffs)) {
		report.add("  discordgo changes Python embeds: %s (%d times)", pattern, outboxDiffs[pattern])
	}

	report.add("Go rewrites the Python-written rows unchanged:")
	rewriteRows(ctx, t, db, path, report, "python-written")
	for _, line := range logs.notable() {
		report.add("  log: %s", line)
	}
}

// TestCompatOutboxPayloadsDecode decodes every outbox payload in the copy
// the way the Go outbox sends it, and encodes it again. Go never rewrites a
// saved payload, so a difference changes only what Discord receives.
func TestCompatOutboxPayloadsDecode(t *testing.T) {
	dir := compatCopy(t)
	report := newCompatReport(t)
	path := filepath.Join(dir, compatDatabase)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT id, tracker, payload, sent_at IS NULL AND dead = 0 FROM outbox ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	total, pending, exact, escapes := 0, 0, 0, 0
	trackers := map[string]int{}
	patterns := map[string]int{}
	examples := map[string]int64{}
	for rows.Next() {
		var id int64
		var tracker, text string
		var isPending bool
		if err := rows.Scan(&id, &tracker, &text, &isPending); err != nil {
			t.Fatal(err)
		}
		total++
		trackers[tracker]++
		if isPending {
			pending++
		}
		var message struct {
			Content *string           `json:"content"`
			Embeds  []json.RawMessage `json:"embeds"`
		}
		if err := json.Unmarshal([]byte(text), &message); err != nil {
			t.Errorf("outbox %d: cannot decode the payload: %v", id, err)
			continue
		}
		alert := store.Alert{Content: message.Content}
		for i, raw := range message.Embeds {
			var embed *discordgo.MessageEmbed
			if err := json.Unmarshal(raw, &embed); err != nil || embed == nil {
				t.Errorf("outbox %d: cannot decode embed %d: %v", id, i, err)
				continue
			}
			alert.Embeds = append(alert.Embeds, embed)
		}
		again, err := alert.Payload()
		if err != nil {
			t.Fatal(err)
		}
		match, _ := compareJSON([]byte(text), again)
		switch match {
		case sameBytes:
			exact++
			continue
		case sameTokens:
			escapes++
			continue
		}
		diffs, err := diffJSON([]byte(text), again)
		if err != nil {
			t.Fatal(err)
		}
		if len(diffs) == 0 {
			// Only the key order differs, which Discord ignores.
			escapes++
			continue
		}
		for _, diff := range diffs {
			pattern := diffPattern(diff)
			if patterns[pattern] == 0 {
				examples[pattern] = id
			}
			patterns[pattern]++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	report.add("outbox rows: %d (%d pending), by tracker: %v", total, pending, trackers)
	report.add("decoded and encoded again: %d byte-identical, %d same values (key order or escapes only), %d with value changes",
		exact, escapes, total-exact-escapes)
	for _, pattern := range slices.Sorted(maps.Keys(patterns)) {
		report.add("  %s: %d times (first in outbox row %d)", pattern, patterns[pattern], examples[pattern])
	}
}

var indexPattern = regexp.MustCompile(`\[\d+\]`)

// diffPattern turns a diff line into a group key: array indexes become []
// and the old value is dropped.
func diffPattern(diff string) string {
	diff = indexPattern.ReplaceAllString(diff, "[]")
	if i := strings.Index(diff, " (was "); i >= 0 {
		diff = diff[:i]
	}
	if i := strings.Index(diff, ": was "); i >= 0 {
		return diff[:i] + ": changed"
	}
	if i := strings.Index(diff, ": added ("); i >= 0 {
		return diff[:i] + ": added"
	}
	return diff
}

func equalContent(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func rowKeys(document string) ([]string, error) {
	data := store.NewMap[json.RawMessage](0)
	if err := data.UnmarshalJSON([]byte(document)); err != nil {
		return nil, err
	}
	return data.Keys(), nil
}
