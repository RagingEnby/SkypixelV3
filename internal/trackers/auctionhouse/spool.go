package auctionhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"go.mongodb.org/mongo-driver/v2/bson"
	_ "modernc.org/sqlite"

	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
)

// Each scanner owns one spool. A scan checkpoints its documents before
// publishing its cursor. A crash between the two commits can replay an
// upsert, but cannot leave the cursor ahead of the documents.
type uploadSpool struct {
	sink    Uploads
	path    string
	pending [][]byte
	// During normal operation the sink already has the documents. After
	// a restart or failed flush, read the backlog from disk in order.
	backlog   bool
	queued    int   // documents in the sink since its last successful flush
	forwarded int   // prefix of pending already in the sink
	through   int64 // last sequence handed to the sink, awaiting Flush
}

func newUploadSpool(statePath, collection string, sink Uploads) *uploadSpool {
	path := filepath.Join(filepath.Dir(statePath), "upload-spool", UploadDatabase+"."+collection+".db")
	_, err := os.Stat(path)
	return &uploadSpool{path: path, sink: sink, backlog: !errors.Is(err, os.ErrNotExist)}
}

func (s *uploadSpool) open() (*sql.DB, error) {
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

func (s *uploadSpool) Append(doc bson.D) error {
	data, err := bson.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode auction for upload: %w", err)
	}
	// Don't overflow the in-memory queue or put newer upserts ahead of
	// records that still need replay.
	if !s.backlog && s.queued < mongostore.DefaultMaxQueueDocs {
		if err := s.sink.Append(doc); err != nil {
			return err
		}
		s.queued++
		s.forwarded++
	} else {
		s.backlog = true
	}
	s.pending = append(s.pending, data)
	return nil
}

// checkpoint writes the whole scan in one transaction. On error the caller
// keeps the old cursor and the next scan can collect the same records.
func (s *uploadSpool) checkpoint(ctx context.Context) error {
	if len(s.pending) == 0 {
		return nil
	}
	defer func() { s.pending, s.forwarded = nil, 0 }()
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
	through := s.through
	for i, data := range s.pending {
		result, err := stmt.ExecContext(ctx, data)
		if err != nil {
			return err
		}
		if i+1 == s.forwarded {
			through, err = result.LastInsertId()
			if err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.through = through
	return nil
}

func (s *uploadSpool) replay(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT seq, doc FROM uploads ORDER BY seq LIMIT ?", mongostore.BatchSize)
	if err != nil {
		return err
	}
	defer rows.Close()
	// MongoDB executes a batch unordered. Send successive updates to
	// the same auction in separate batches so an old bid cannot win.
	seen := make(map[string]bool)
	for rows.Next() {
		var seq int64
		var raw []byte
		if err := rows.Scan(&seq, &raw); err != nil {
			return err
		}
		var doc bson.D
		if err := bson.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("read auction upload %d: %w", seq, err)
		}
		value, _ := lookup(doc, "_id")
		if id, ok := value.(string); ok {
			if seen[id] {
				break
			}
			seen[id] = true
		}
		if err := s.sink.Append(doc); err != nil {
			return err
		}
		s.through = seq
	}
	return rows.Err()
}

func (s *uploadSpool) Flush(ctx context.Context) (err error) {
	// A cancelled scan or a panic can skip checkpoint. Its cursor stayed
	// put, so do not mix that partial scan with the next one.
	s.pending, s.forwarded = nil, 0
	// Keep later scans on disk until every older batch is acknowledged,
	// including when SQLite fails after a successful upsert.
	defer func() {
		if err != nil {
			s.backlog = true
		}
	}()
	if s.through == 0 && (!s.backlog || s.queued > 0) {
		if err := s.sink.Flush(ctx); err != nil {
			return err
		}
		s.queued = 0
		if !s.backlog {
			return nil
		}
	}
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	for {
		if s.through == 0 {
			if err := s.replay(ctx, db); err != nil {
				return err
			}
			if s.through == 0 {
				s.backlog = false
				return nil
			}
		}
		if err := s.sink.Flush(ctx); err != nil {
			return err
		}
		s.queued = 0
		if _, err := db.ExecContext(ctx, "DELETE FROM uploads WHERE seq <= ?", s.through); err != nil {
			return err
		}
		s.through = 0
		if !s.backlog {
			return nil
		}
	}
}

func (s *uploadSpool) Close(ctx context.Context) error {
	var err error
	if s.through != 0 || s.backlog {
		err = s.Flush(ctx)
	}
	return errors.Join(err, s.sink.Close(ctx))
}
