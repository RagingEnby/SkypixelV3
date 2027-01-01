// Package uploadspool keeps MongoDB uploads in a SQLite file until MongoDB
// takes them, and sends them in the background. A poll never waits for
// MongoDB, and a restart during an outage loses nothing.
//
// The files have the same format and place as the Python bot's, so either bot
// can send what the other left behind.
package uploadspool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	_ "modernc.org/sqlite"

	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
)

// LoggerName is the Python logger name that the upload log lines keep.
const LoggerName string = "skypixel.storage.mongo"

// CloseTimeout limits the whole last upload at shutdown. The documents are on
// disk by then, and the next start sends whatever is left.
const CloseTimeout time.Duration = 10 * time.Second

// ErrClosed is returned by Append, Save, and Flush after Close.
var ErrClosed error = errors.New("the upload spool has shut down")

// Sink uploads documents to one collection. A failed Flush keeps its
// documents for the next one. *mongostore.UploadQueue implements it.
type Sink interface {
	Append(doc bson.D) error
	Flush(ctx context.Context) error
	Close(ctx context.Context) error
}

// Spool holds the uploads for one collection. It is safe for concurrent use.
type Spool struct {
	path         string
	name         string
	sink         Sink
	logger       *slog.Logger
	closeTimeout time.Duration
	// ctx stops the background upload when Close cancels it.
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// pending are encoded documents that are not on disk yet.
	pending [][]byte
	closed  bool
	// sender is closed when the background upload ends. nil means none runs.
	sender chan struct{}

	// fileMu lets one connection use the file at a time.
	fileMu sync.Mutex

	// sendMu lets one upload run at a time. It guards the fields below.
	sendMu sync.Mutex
	// through is the last row handed to the sink and not yet deleted, or 0.
	through int64
	failing bool
}

// New returns the spool for db.collection in storageDir. It opens no file.
func New(storageDir, db, collection string, sink Sink, logger *slog.Logger) *Spool {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Spool{
		path:         filepath.Join(storageDir, "upload-spool", db+"."+collection+".db"),
		name:         collection,
		sink:         sink,
		logger:       logger,
		closeTimeout: CloseTimeout,
		ctx:          ctx,
		cancel:       cancel,
	}
}

// Append queues doc for the next Save. It logs and drops a document that BSON
// cannot hold, because MongoDB could never take it.
func (s *Spool) Append(doc bson.D) error {
	data, err := bson.Marshal(doc)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if err != nil {
		var id any
		for _, field := range doc {
			if field.Key == "_id" {
				id = field.Value
			}
		}
		s.logger.Error(fmt.Sprintf("Dropped a document that MongoDB cannot encode from %s: %v", s.name, id), "error", err)
		return nil
	}
	s.pending = append(s.pending, data)
	return nil
}

// Save writes the queued documents to disk in one transaction. On an error it
// forgets them, so the caller must keep its cursor and collect them again.
func (s *Spool) Save(ctx context.Context) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return s.save(ctx)
}

func (s *Spool) save(ctx context.Context) error {
	// Take the file first, so two saves keep the order of their documents.
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	s.mu.Lock()
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO uploads(doc) VALUES (?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, data := range pending {
		if _, err := stmt.ExecContext(ctx, data); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Flush saves the queued documents and uploads everything on disk in the
// background. It returns once the save is done. It logs a failed upload, and
// the next Flush tries again.
func (s *Spool) Flush(ctx context.Context) error {
	if err := s.Save(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.sender != nil {
		// That upload also takes the rows saved above, or the next one does.
		return nil
	}
	done := make(chan struct{})
	s.sender = done
	go func() {
		defer func() {
			s.mu.Lock()
			s.sender = nil
			s.mu.Unlock()
			close(done)
		}()
		s.report(safego.Call(func() error { return s.upload(s.ctx) }))
	}()
	return nil
}

// report logs the first failure as an error and the rest quietly, so an
// outage does not post an error every poll.
func (s *Spool) report(err error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	switch {
	case err == nil:
		if s.failing {
			s.logger.Info(fmt.Sprintf("Uploads to %s work again.", s.name))
		}
		s.failing = false
	case s.ctx.Err() != nil:
		// Close stopped the upload. It tries once more and logs the result.
	case s.failing:
		s.logger.Debug(fmt.Sprintf("Still cannot upload to %s.", s.name), "error", err)
	default:
		s.failing = true
		s.logger.Error(fmt.Sprintf("Cannot upload to %s. The documents stay queued.", s.name), "error", err)
	}
}

// upload sends the rows on disk, oldest first, and deletes each batch once
// MongoDB has it. If MongoDB or the delete fails, the next upload goes on
// with the same batch, so an older copy never follows a newer one.
func (s *Spool) upload(ctx context.Context) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	for {
		if s.through == 0 {
			if err := s.read(ctx); err != nil {
				return err
			}
			if s.through == 0 {
				return nil
			}
		}
		if err := s.sink.Flush(ctx); err != nil {
			return err
		}
		if err := s.remove(ctx); err != nil {
			return fmt.Errorf("delete uploaded rows: %w", err)
		}
		s.through = 0
	}
}

// read hands the oldest batch to the sink. The caller holds sendMu.
func (s *Spool) read(ctx context.Context) error {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	if _, err := os.Stat(s.path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT seq, doc FROM uploads ORDER BY seq LIMIT ?", mongostore.BatchSize)
	if err != nil {
		return err
	}
	defer rows.Close()
	// MongoDB executes a batch unordered. Send successive updates to the same
	// document in separate batches so an old bid cannot win.
	seen := make(map[string]bool)
	for rows.Next() {
		var seq int64
		var raw []byte
		if err := rows.Scan(&seq, &raw); err != nil {
			return err
		}
		var doc bson.D
		if err := bson.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("read upload %d: %w", seq, err)
		}
		id := bson.Raw(raw).Lookup("_id").String()
		if seen[id] {
			break
		}
		seen[id] = true
		if err := s.sink.Append(doc); err != nil {
			return err
		}
		s.through = seq
	}
	return rows.Err()
}

// remove deletes the uploaded rows. The caller holds sendMu.
func (s *Spool) remove(ctx context.Context) error {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "DELETE FROM uploads WHERE seq <= ?", s.through)
	return err
}

// open opens the file. The caller holds fileMu.
func (s *Spool) open() (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0755); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(s.path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("CREATE TABLE IF NOT EXISTS uploads (seq INTEGER PRIMARY KEY AUTOINCREMENT, doc BLOB NOT NULL)"); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Close saves the queued documents, tries one short upload, and closes the
// sink. An upload that fails is only a warning, because the documents stay on
// disk for the next start. Later calls do nothing.
func (s *Spool) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	sender := s.sender
	s.mu.Unlock()
	s.cancel()
	if sender != nil {
		<-sender
	}
	saveErr := s.save(ctx)
	// The sink tries its own last upload in Close, so it shares the limit.
	limited, cancel := context.WithTimeout(ctx, s.closeTimeout)
	defer cancel()
	uploadErr := s.upload(limited)
	closeErr := s.sink.Close(limited)
	if uploadErr != nil {
		s.logger.Warn(fmt.Sprintf("Cannot upload to %s before shutdown. The documents stay in %s for the next start.", s.name, s.path),
			"error", errors.Join(uploadErr, closeErr))
		closeErr = nil
	}
	return errors.Join(saveErr, closeErr)
}
