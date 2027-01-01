package mongostore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const (
	// BatchSize is the most documents one bulk write carries.
	BatchSize int = 1000
	// DefaultMaxQueueDocs is how many documents a queue holds before it drops
	// new ones.
	DefaultMaxQueueDocs int = 50_000
	// maxLoggedIDs limits the _id values listed in one log message.
	maxLoggedIDs int = 10
	// WriteTimeout limits one batch. A locked server (fsyncLock) holds a
	// write without failing it, and the upload would wait forever. The driver
	// also sends the limit to the server, so an abandoned write does not run
	// later. The batch stays queued and the next upload sends it again.
	WriteTimeout time.Duration = time.Minute
)

// transientWriteErrors are the write error codes that mean the server did not
// finish the write, not that the document is bad. A batch with one of these is
// kept and sent again.
var transientWriteErrors = map[int]bool{
	6:     true, // HostUnreachable
	7:     true, // HostNotFound
	50:    true, // MaxTimeMSExpired
	89:    true, // NetworkTimeout
	91:    true, // ShutdownInProgress
	112:   true, // WriteConflict
	189:   true, // PrimarySteppedDown
	262:   true, // ExceededTimeLimit
	371:   true, // UserWritesBlocked
	9001:  true, // SocketException
	10107: true, // NotWritablePrimary
	11600: true, // InterruptedAtShutdown
	11602: true, // InterruptedDueToReplStateChange
	13435: true, // NotPrimaryNoSecondaryOk
	13436: true, // NotPrimaryOrSecondary
	14031: true, // OutOfDiskSpace
}

// ErrQueueClosed is returned by Append after Close.
var ErrQueueClosed = errors.New("the upload queue has shut down")

// batchWriter is the part of a Collection that a queue uses.
type batchWriter interface {
	Name() string
	UpdateMany(ctx context.Context, docs []bson.D) (*mongo.BulkWriteResult, error)
	Close(ctx context.Context) error
}

// UploadQueue collects documents and upserts them into one collection in
// batches. It is safe for concurrent use.
type UploadQueue struct {
	collection batchWriter
	logger     *slog.Logger
	maxDocs    int

	// flushMu lets one flush or close run at a time. It is taken before mu.
	flushMu sync.Mutex
	mu      sync.Mutex
	docs    []bson.D
	dropped int
	closed  bool
}

// UploadQueue returns a queue that upserts into db.collection through the
// shared client for uri.
func (p *Clients) UploadQueue(uri, db, collection string) *UploadQueue {
	return newUploadQueue(p.Collection(uri, db, collection), p.logger)
}

func newUploadQueue(collection batchWriter, logger *slog.Logger) *UploadQueue {
	return &UploadQueue{collection: collection, logger: logger, maxDocs: DefaultMaxQueueDocs}
}

// Collection returns the collection the queue writes to, or nil when it was
// built around another writer in a test.
func (q *UploadQueue) Collection() *Collection {
	collection, _ := q.collection.(*Collection)
	return collection
}

// Append queues doc. When the queue is full it drops doc, because a flush in
// progress removes its batch from the front of the queue by position.
func (q *UploadQueue) Append(doc bson.D) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrQueueClosed
	}
	if len(q.docs) >= q.maxDocs {
		if q.dropped == 0 {
			q.logger.Warn(fmt.Sprintf("The %s upload queue is full. Dropping new documents.", q.collection.Name()))
		}
		q.dropped++
		return nil
	}
	q.docs = append(q.docs, doc)
	return nil
}

// Len returns the number of queued documents.
func (q *UploadQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.docs)
}

// Dropped returns the number of documents dropped since the last flush.
func (q *UploadQueue) Dropped() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// Flush uploads every queued document. Documents appended while it runs are
// uploaded too. On an error the batch that failed stays queued.
func (q *UploadQueue) Flush(ctx context.Context) error {
	q.flushMu.Lock()
	defer q.flushMu.Unlock()
	if err := q.flushQueue(ctx); err != nil {
		return err
	}
	q.mu.Lock()
	dropped := q.dropped
	q.dropped = 0
	q.mu.Unlock()
	if dropped > 0 {
		q.logger.Warn(fmt.Sprintf("The %s upload queue dropped %d documents.", q.collection.Name(), dropped))
	}
	return nil
}

// Close uploads the queued documents and releases the collection, even when
// the upload fails. Append fails after Close, and later calls do nothing.
func (q *UploadQueue) Close(ctx context.Context) error {
	q.flushMu.Lock()
	defer q.flushMu.Unlock()
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil
	}
	q.closed = true
	q.mu.Unlock()
	flushErr := q.flushQueue(ctx)
	closeErr := q.collection.Close(ctx)
	return errors.Join(flushErr, closeErr)
}

// flushQueue writes the queue in batches of BatchSize until it is empty. The
// caller holds flushMu, so the batch stays at the front of the queue while it
// is written: Append only adds at the end.
func (q *UploadQueue) flushQueue(ctx context.Context) error {
	for {
		q.mu.Lock()
		batch := slices.Clone(q.docs[:min(len(q.docs), BatchSize)])
		q.mu.Unlock()
		if len(batch) == 0 {
			return nil
		}
		err := q.write(ctx, batch)
		if err != nil {
			var bulkErr mongo.BulkWriteException
			if errors.As(err, &bulkErr) {
				// The batch is unordered, so MongoDB wrote every document it did
				// not reject. Retrying would only repeat the rejected documents.
				// But a timeout or a full disk says nothing about the document,
				// so keep those batches.
				if len(bulkErr.WriteErrors) == 0 || slices.ContainsFunc(bulkErr.WriteErrors, isTransient) {
					return err
				}
				ids := make([]any, 0, min(len(bulkErr.WriteErrors), maxLoggedIDs))
				for _, writeErr := range bulkErr.WriteErrors[:min(len(bulkErr.WriteErrors), maxLoggedIDs)] {
					if writeErr.Index >= 0 && writeErr.Index < len(batch) {
						ids = append(ids, documentID(batch[writeErr.Index]))
					}
				}
				q.logger.Error(fmt.Sprintf("MongoDB rejected %d documents in %s: %s",
					len(bulkErr.WriteErrors), q.collection.Name(), formatIDs(ids)))
			} else {
				// The driver encodes on the client, so one document it cannot
				// encode fails the whole batch before anything is sent. Keeping
				// the batch would block the queue forever, so drop only the
				// documents that cannot be encoded and go on.
				var bad []int
				for i, doc := range batch {
					if !encodable(doc) {
						bad = append(bad, i)
					}
				}
				if len(bad) == 0 {
					return err
				}
				ids := make([]any, 0, min(len(bad), maxLoggedIDs))
				for _, i := range bad[:min(len(bad), maxLoggedIDs)] {
					ids = append(ids, documentID(batch[i]))
				}
				q.logger.Error(fmt.Sprintf("Dropped %d documents that MongoDB cannot encode from %s: %s",
					len(bad), q.collection.Name(), formatIDs(ids)))
				q.mu.Lock()
				for _, i := range slices.Backward(bad) {
					q.docs = slices.Delete(q.docs, i, i+1)
				}
				q.mu.Unlock()
				continue
			}
		}
		q.mu.Lock()
		q.docs = slices.Delete(q.docs, 0, len(batch))
		q.mu.Unlock()
	}
}

// write sends one batch and gives up after WriteTimeout.
func (q *UploadQueue) write(ctx context.Context, batch []bson.D) error {
	ctx, cancel := context.WithTimeout(ctx, WriteTimeout)
	defer cancel()
	_, err := q.collection.UpdateMany(ctx, batch)
	return err
}

func isTransient(err mongo.BulkWriteError) bool { return transientWriteErrors[err.Code] }

// encodable reports whether the driver can encode doc as BSON.
func encodable(doc bson.D) bool {
	_, err := bson.Marshal(doc)
	return err == nil
}

// documentID returns the _id field of doc, or nil.
func documentID(doc bson.D) any {
	for _, field := range doc {
		if field.Key == "_id" {
			return field.Value
		}
	}
	return nil
}

// formatIDs writes ids the way Python prints a list, so the log lines read
// as they did: [1, 'a', None].
func formatIDs(ids []any) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		switch typed := id.(type) {
		case nil:
			parts[i] = "None"
		case string:
			parts[i] = pythonStringRepr(typed)
		case bool:
			parts[i] = strings.ToUpper(strconv.FormatBool(typed)[:1]) + strconv.FormatBool(typed)[1:]
		default:
			parts[i] = fmt.Sprint(typed)
		}
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// pythonStringRepr quotes s as Python's repr does for plain text: single
// quotes, or double quotes when s holds a single quote and no double quote.
func pythonStringRepr(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `\'`) + "'"
}
