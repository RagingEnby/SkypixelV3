// Package store keeps tracker state and pending alerts in one SQLite
// database, storage/skypixel.db, with the same schema as the Python bot.
//
// Each tracker keeps its state as one JSON document in the state table. A
// poll saves its new state and the alerts it found in one transaction, so the
// bot never keeps a state change without its alerts or sends alerts for a
// state it did not save. The outbox package delivers the saved alerts.
//
// A started write always finishes, even when its context is cancelled, so a
// caller that stops never leaves its in-memory state behind the database.
// A write mutex keeps the bot's own writes in order.
package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	// The pure Go SQLite driver, registered as "sqlite".
	_ "modernc.org/sqlite"
)

// SchemaVersion is stored in PRAGMA user_version. 0 means a new file.
const SchemaVersion int = 1

// Schema creates the tables. It must stay identical to the Python bot's.
const Schema string = `
CREATE TABLE state (
    tracker TEXT PRIMARY KEY,
    json TEXT NOT NULL
);
CREATE TABLE outbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tracker TEXT NOT NULL,
    channel_id INTEGER NOT NULL,
    thread_id INTEGER,
    payload TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_try REAL NOT NULL,
    created_at REAL NOT NULL,
    sent_at REAL,
    dead INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX outbox_due ON outbox (next_try) WHERE sent_at IS NULL AND dead = 0;
`

// LegacyStateFiles are the state files the bot kept before it used SQLite.
// Each one becomes the state row with the file's name. items.json stays a
// file.
var LegacyStateFiles = [...]string{
	"alpha",
	"auctions",
	"dmnotices",
	"firesales",
	"jobs",
	"motd",
	"ranks",
	"version",
	"zones",
}

// LegacyTracker is the tracker name of alerts imported from
// notifications.json.
const LegacyTracker string = "migrated"

// LegacySuffix is added to an imported file's name, as in
// ranks.json.migrated.
const LegacySuffix string = ".migrated"

// busyTimeout matches the Python connection's timeout=30.
const busyTimeout = 30 * time.Second

// Alert is one Discord message for the outbox to send.
type Alert struct {
	ImagePNG  []byte
	ChannelID int64
	// ThreadID is 0 when the message goes to the channel itself.
	ThreadID int64
	// Content is nil for no text. An empty string is saved as "".
	Content *string
	Embeds  []*discordgo.MessageEmbed
	// Auction, when set, keeps the Current Bid field of the sent message up
	// to date.
	Auction *AuctionBid
}

// Payload returns the text saved in the outbox payload column.
func (a Alert) Payload() ([]byte, error) {
	embeds := make([]json.RawMessage, 0, len(a.Embeds))
	for _, embed := range a.Embeds {
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(embed); err != nil {
			return nil, fmt.Errorf("encode an alert embed: %w", err)
		}
		trimNewline(&buf)
		embeds = append(embeds, buf.Bytes())
	}
	return encodePayload(payload{Content: a.Content, Embeds: embeds, ImagePNG: a.ImagePNG, Auction: a.Auction})
}

type payload struct {
	ImagePNG []byte            `json:"image_png,omitempty"`
	Content  *string           `json:"content"`
	Embeds   []json.RawMessage `json:"embeds"`
	Auction  *AuctionBid       `json:"auction,omitempty"`
}

func encodePayload(message payload) ([]byte, error) {
	if message.Embeds == nil {
		message.Embeds = []json.RawMessage{}
	}
	return EncodePythonJSON(message, 0)
}

// PendingAlert is an unsent alert read back from the outbox. Embeds stay as
// saved JSON, so one malformed embed fails only its own send.
type PendingAlert struct {
	ImagePNG  []byte
	ID        int64
	ChannelID int64
	ThreadID  int64
	Content   *string
	Embeds    []json.RawMessage
	Auction   *AuctionBid
	Attempts  int
	CreatedAt float64
}

// WritePoint names a step of a write where a WriteHook runs.
type WritePoint string

const (
	// PointSave runs inside a save's transaction, before the state row.
	PointSave WritePoint = "save"
	// PointSaveAlerts runs inside a save's transaction, after the state row
	// and before the alert rows.
	PointSaveAlerts WritePoint = "save-alerts"
	// PointUpdate runs inside an outbox update's transaction.
	PointUpdate WritePoint = "update"
)

// WriteHook can fail a write at a WritePoint. Tests use it the way the
// Python tests patched Database._save and Database._update. tracker is
// empty for outbox updates.
type WriteHook func(point WritePoint, tracker string) error

// DB is the state database. It is safe for concurrent use.
type DB struct {
	path    string
	sql     *sql.DB
	writeMu sync.Mutex
	saved   chan struct{}
	bids    chan struct{}
	logger  *slog.Logger
	hook    atomic.Pointer[WriteHook]
}

// Now returns the current Unix time in seconds, as Python's time.time().
func Now() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// Open opens or creates the database at path. A new database imports the
// old JSON state files from legacyDir in the same transaction that creates
// the tables, then renames them with LegacySuffix. An empty legacyDir skips
// the import.
func Open(ctx context.Context, path string, legacyDir string, logger *slog.Logger) (*DB, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create the database folder: %w", err)
	}
	dsn := path + "?_pragma=busy_timeout(" + fmt.Sprint(busyTimeout.Milliseconds()) + ")&_txlock=immediate"
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	db := &DB{
		path:   path,
		sql:    sqlDB,
		saved:  make(chan struct{}, 1),
		bids:   make(chan struct{}, 1),
		logger: logger,
	}
	if err := db.init(ctx, legacyDir); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) init(ctx context.Context, legacyDir string) error {
	var mode string
	if err := db.sql.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return fmt.Errorf("turn on WAL mode in %s: %w", db.path, err)
	}
	version, err := userVersion(ctx, db.sql)
	if err != nil {
		return err
	}
	if version == 0 {
		if err := db.create(ctx, legacyDir); err != nil {
			return err
		}
	}
	return db.write(ctx, createAuctionTables)
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func userVersion(ctx context.Context, q queryer) (int, error) {
	var version int
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read the schema version: %w", err)
	}
	return version, nil
}

// create makes the tables and imports the JSON files in one transaction.
func (db *DB) create(ctx context.Context, legacyDir string) error {
	var imported []string
	var files []string
	created := false
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		version, err := userVersion(ctx, tx)
		if err != nil {
			return err
		}
		if version != 0 {
			return nil
		}
		for _, statement := range strings.Split(Schema, ";") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create the schema: %w", err)
			}
		}
		if legacyDir != "" {
			imported, files, err = importLegacy(ctx, tx, legacyDir)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
			return fmt.Errorf("set the schema version: %w", err)
		}
		created = true
		return nil
	})
	if err != nil || !created {
		return err
	}
	db.logger.Info(fmt.Sprintf("Created the state database at %s.", db.path))
	for _, line := range imported {
		db.logger.Info(line)
	}
	db.retireLegacy(files)
	return nil
}

// retireLegacy renames the imported JSON files so they can never be imported
// again. If the database were lost while the files kept their names, the
// next start would import their stale state and send every old pending alert
// again.
func (db *DB) retireLegacy(files []string) {
	for _, path := range files {
		if err := os.Rename(path, path+LegacySuffix); err != nil {
			db.logger.Error(fmt.Sprintf("Cannot rename %s after importing it.", path), "error", err)
		}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

// importLegacy copies the JSON state files into the new tables. It returns
// the log lines and the files it read. The caller renames the files after
// the transaction commits.
func importLegacy(ctx context.Context, tx *sql.Tx, dir string) ([]string, []string, error) {
	var imported []string
	var files []string
	for _, name := range LegacyStateFiles {
		path := filepath.Join(dir, name+".json")
		if !exists(path) {
			continue
		}
		data, err := ReadJSON(path)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, path)
		document, err := data.MarshalJSON()
		if err != nil {
			return nil, nil, fmt.Errorf("encode %s: %w", path, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO state (tracker, json) VALUES (?, ?)", name, string(document)); err != nil {
			return nil, nil, fmt.Errorf("import %s: %w", path, err)
		}
		imported = append(imported, fmt.Sprintf("Imported %s into the state database (%d keys).", path, data.Len()))
	}
	path := filepath.Join(dir, "notifications.json")
	if exists(path) {
		pending, err := ReadJSON(path)
		if err != nil {
			return nil, nil, err
		}
		// A message listed as delivered in an event was sent, but the bot
		// stopped before it could remove the message from notifications.json.
		eventsPath := filepath.Join(dir, "notifications.events.json")
		events, err := ReadJSON(eventsPath)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, path)
		if exists(eventsPath) {
			files = append(files, eventsPath)
		}
		delivered := deliveredKeys(events)
		statement, err := tx.PrepareContext(ctx, "INSERT INTO outbox (tracker, channel_id, thread_id, payload, next_try, created_at) VALUES (?, ?, ?, ?, ?, ?)")
		if err != nil {
			return nil, nil, fmt.Errorf("import %s: %w", path, err)
		}
		defer statement.Close()
		rows, skipped := 0, 0
		for key, raw := range pending.All() {
			if _, ok := delivered[key]; ok {
				skipped++
				continue
			}
			message, ok := legacyMessage(raw)
			if !ok {
				skipped++
				continue
			}
			body, err := encodePayload(payload{Content: message.content, Embeds: message.embeds})
			if err != nil {
				return nil, nil, fmt.Errorf("import %s: %w", path, err)
			}
			if _, err := statement.ExecContext(ctx, LegacyTracker, message.channelID, nullableID(message.threadID), string(body), 0.0, message.createdAt); err != nil {
				return nil, nil, fmt.Errorf("import %s: %w", path, err)
			}
			rows++
		}
		imported = append(imported, fmt.Sprintf(
			"Imported %d pending alerts from %s and skipped %d that were delivered or malformed.", rows, path, skipped))
	}
	if len(imported) == 0 {
		imported = append(imported, fmt.Sprintf("Found no JSON state files to import in %s.", dir))
	}
	return imported, files, nil
}

func deliveredKeys(events *Map[json.RawMessage]) map[string]struct{} {
	delivered := make(map[string]struct{})
	for _, raw := range events.All() {
		var event Map[json.RawMessage]
		if event.UnmarshalJSON(raw) != nil {
			continue
		}
		keys, ok := event.Get("delivered")
		if !ok {
			continue
		}
		var list []json.RawMessage
		if json.Unmarshal(keys, &list) != nil {
			continue
		}
		for _, item := range list {
			var key string
			if json.Unmarshal(item, &key) == nil {
				delivered[key] = struct{}{}
			}
		}
	}
	return delivered
}

type legacyAlert struct {
	channelID int64
	threadID  int64
	content   *string
	embeds    []json.RawMessage
	createdAt float64
}

// legacyMessage checks one notifications.json entry with the Python rules.
func legacyMessage(raw json.RawMessage) (legacyAlert, bool) {
	var message Map[json.RawMessage]
	if message.UnmarshalJSON(raw) != nil {
		return legacyAlert{}, false
	}
	var result legacyAlert
	channel, ok := message.Get("channel_id")
	if !ok || !jsonInt(channel, &result.channelID) {
		return legacyAlert{}, false
	}
	if content, ok := message.Get("content"); ok && !isNull(content) {
		var text string
		if json.Unmarshal(content, &text) != nil {
			return legacyAlert{}, false
		}
		result.content = &text
	}
	if thread, ok := message.Get("thread_id"); ok && !isNull(thread) {
		if !jsonInt(thread, &result.threadID) {
			return legacyAlert{}, false
		}
	}
	// Python read message.get("embeds") or [], so any false value is an
	// empty list.
	if embeds, ok := message.Get("embeds"); ok && !falsy(embeds) {
		if json.Unmarshal(embeds, &result.embeds) != nil {
			return legacyAlert{}, false
		}
	}
	// A message saved before messages recorded their age starts its clock
	// now, so it still gets the full retry window.
	result.createdAt = Now()
	if created, ok := message.Get("created_at"); ok {
		var number json.Number
		if json.Unmarshal(created, &number) != nil {
			return legacyAlert{}, false
		}
		value, err := number.Float64()
		if err != nil {
			return legacyAlert{}, false
		}
		result.createdAt = value
	}
	return result, true
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func falsy(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "null", "false", "0", `""`, "[]", "{}":
		return true
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		value, err := number.Float64()
		return err == nil && value == 0
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		return len(list) == 0
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil {
		return len(object) == 0
	}
	return false
}

// jsonInt reads a JSON integer into out. Floats and other types fail.
func jsonInt(raw json.RawMessage, out *int64) bool {
	var number json.Number
	if json.Unmarshal(raw, &number) != nil {
		return false
	}
	value, err := number.Int64()
	if err != nil {
		return false
	}
	*out = value
	return true
}

func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// Path returns the database file path.
func (db *DB) Path() string { return db.path }

// Close closes the database.
func (db *DB) Close() error { return db.sql.Close() }

// SetWriteHook installs a hook that runs at each WritePoint. nil removes it.
func (db *DB) SetWriteHook(hook WriteHook) {
	if hook == nil {
		db.hook.Store(nil)
		return
	}
	db.hook.Store(&hook)
}

func (db *DB) runHook(point WritePoint, tracker string) error {
	if hook := db.hook.Load(); hook != nil {
		return (*hook)(point, tracker)
	}
	return nil
}

// AlertsSaved receives a value after a save that added alerts, so the outbox
// can send them without waiting for its next poll. It holds at most one
// value, like a set asyncio.Event.
func (db *DB) AlertsSaved() <-chan struct{} { return db.saved }

// write runs fn in a BEGIN IMMEDIATE transaction under the write mutex. It
// ignores cancellation of ctx, so a started write always commits or rolls
// back before write returns.
func (db *DB) write(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	ctx = context.WithoutCancel(ctx)
	db.writeMu.Lock()
	defer db.writeMu.Unlock()
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin a transaction: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("roll back: %w", rollbackErr))
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// LoadState returns a tracker's saved state document and whether it exists.
func (db *DB) LoadState(ctx context.Context, tracker string) (json.RawMessage, bool, error) {
	var document string
	err := db.sql.QueryRowContext(ctx, "SELECT json FROM state WHERE tracker = ?", tracker).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load %s state: %w", tracker, err)
	}
	return json.RawMessage(document), true, nil
}

// Commit saves a tracker's state and its new alerts in one transaction.
// state is encoded as JSON; a json.RawMessage or []byte is saved as is.
func (db *DB) Commit(ctx context.Context, tracker string, state any, alerts []Alert) error {
	document, err := encodeState(state)
	if err != nil {
		return fmt.Errorf("encode %s state: %w", tracker, err)
	}
	payloads := make([]string, len(alerts))
	for i, alert := range alerts {
		body, err := alert.Payload()
		if err != nil {
			return err
		}
		payloads[i] = string(body)
	}
	now := Now()
	err = db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := db.runHook(PointSave, tracker); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO state (tracker, json) VALUES (?, ?) ON CONFLICT (tracker) DO UPDATE SET json = excluded.json",
			tracker, document); err != nil {
			return fmt.Errorf("save %s state: %w", tracker, err)
		}
		if err := db.runHook(PointSaveAlerts, tracker); err != nil {
			return err
		}
		if len(alerts) == 0 {
			return nil
		}
		statement, err := tx.PrepareContext(ctx,
			"INSERT INTO outbox (tracker, channel_id, thread_id, payload, next_try, created_at) VALUES (?, ?, ?, ?, ?, ?)")
		if err != nil {
			return fmt.Errorf("save %s alerts: %w", tracker, err)
		}
		defer statement.Close()
		for i, alert := range alerts {
			if _, err := statement.ExecContext(ctx, tracker, alert.ChannelID, nullableID(alert.ThreadID), payloads[i], now, now); err != nil {
				return fmt.Errorf("save %s alerts: %w", tracker, err)
			}
			if alert.Auction != nil {
				if err := followAuction(ctx, tx, *alert.Auction); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(alerts) > 0 {
		select {
		case db.saved <- struct{}{}:
		default:
		}
	}
	return nil
}

func encodeState(state any) (string, error) {
	switch value := state.(type) {
	case json.RawMessage:
		return string(value), nil
	case []byte:
		return string(value), nil
	}
	data, err := EncodePythonJSON(state, 0)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// DueAlerts returns unsent alerts whose next try is at or before now, oldest
// first. Pass math.Inf(1) to ignore retry delays.
//
// A row whose metadata or payload cannot be decoded is left out. DueAlerts logs an error
// that names the row's id and marks the row dead, so one bad row cannot stop
// every other alert from being sent.
func (db *DB) DueAlerts(ctx context.Context, now float64) ([]PendingAlert, error) {
	alerts, bad, err := db.readDueAlerts(ctx, now)
	if err != nil {
		return nil, err
	}
	// The read has closed its rows, so these writes do not wait on it.
	for _, id := range bad {
		if err := db.update(ctx, "UPDATE outbox SET dead = 1 WHERE id = ?", id); err != nil {
			// The row stays unsent, and the next read skips it again.
			db.logger.Error(fmt.Sprintf("Cannot mark alert %d dead.", id), "error", err)
		}
	}
	return alerts, nil
}

// readDueAlerts separates valid alerts from the IDs of unreadable rows.
func (db *DB) readDueAlerts(ctx context.Context, now float64) ([]PendingAlert, []int64, error) {
	rows, err := db.sql.QueryContext(ctx,
		"SELECT id, channel_id, thread_id, payload, attempts, created_at FROM outbox "+
			"WHERE sent_at IS NULL AND dead = 0 AND next_try <= ? ORDER BY id", now)
	if err != nil {
		return nil, nil, fmt.Errorf("read due alerts: %w", err)
	}
	defer rows.Close()
	var alerts []PendingAlert
	var bad []int64
	for rows.Next() {
		var alert PendingAlert
		var threadID sql.NullInt64
		var body string
		if err := rows.Scan(&alert.ID, &alert.ChannelID, &threadID, &body, &alert.Attempts, &alert.CreatedAt); err != nil {
			// SQLite permits text in integer columns. The primary key is
			// scanned first, so a conversion error isolates just this row.
			if alert.ID == 0 || rows.Err() != nil {
				return nil, nil, fmt.Errorf("read due alerts: %w", err)
			}
			db.logger.Error(fmt.Sprintf("Cannot read the metadata of alert %d, so it will not be sent.", alert.ID), "error", err)
			bad = append(bad, alert.ID)
			continue
		}
		alert.ThreadID = threadID.Int64
		var message payload
		if err := json.Unmarshal([]byte(body), &message); err != nil {
			db.logger.Error(fmt.Sprintf("Cannot read the payload of alert %d, so it will not be sent.", alert.ID), "error", err)
			bad = append(bad, alert.ID)
			continue
		}
		alert.Content = message.Content
		alert.Embeds = message.Embeds
		alert.ImagePNG = message.ImagePNG
		alert.Auction = message.Auction
		alerts = append(alerts, alert)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read due alerts: %w", err)
	}
	return alerts, bad, nil
}

func (db *DB) update(ctx context.Context, query string, args ...any) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := db.runHook(PointUpdate, ""); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

// MarkSent records that Discord accepted the alert.
func (db *DB) MarkSent(ctx context.Context, id int64, now float64) error {
	return db.update(ctx, "UPDATE outbox SET sent_at = ? WHERE id = ?", now, id)
}

// MarkFailed records a failed send and when to try again.
func (db *DB) MarkFailed(ctx context.Context, id int64, attempts int, nextTry float64) error {
	return db.update(ctx, "UPDATE outbox SET attempts = ?, next_try = ? WHERE id = ?", attempts, nextTry, id)
}

// MarkDead stops retrying the alert.
func (db *DB) MarkDead(ctx context.Context, id int64, attempts int) error {
	return db.update(ctx, "UPDATE outbox SET attempts = ?, dead = 1 WHERE id = ?", attempts, id)
}

// Prune deletes finished alerts created before the given time.
func (db *DB) Prune(ctx context.Context, before float64) error {
	return db.update(ctx, "DELETE FROM outbox WHERE (sent_at IS NOT NULL OR dead = 1) AND created_at < ?", before)
}
