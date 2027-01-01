package mongostore

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// fakeWriter stands in for a Collection. update runs for each UpdateMany.
type fakeWriter struct {
	mu     sync.Mutex
	update func(docs []bson.D) error
	events []string
	closed int
}

func (f *fakeWriter) Name() string { return "items" }

func (f *fakeWriter) UpdateMany(_ context.Context, docs []bson.D) (*mongo.BulkWriteResult, error) {
	f.mu.Lock()
	f.events = append(f.events, "update "+idList(docs))
	update := f.update
	f.mu.Unlock()
	if update != nil {
		if err := update(docs); err != nil {
			return nil, err
		}
	}
	return &mongo.BulkWriteResult{}, nil
}

func (f *fakeWriter) Close(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "closed")
	f.closed++
	return nil
}

func (f *fakeWriter) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func idList(docs []bson.D) string {
	ids := make([]any, len(docs))
	for i, doc := range docs {
		ids[i] = documentID(doc)
	}
	return formatIDs(ids)
}

func doc(id any) bson.D { return bson.D{{Key: "_id", Value: id}} }

func newTestQueue(writer *fakeWriter) (*UploadQueue, *bytes.Buffer) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	return newUploadQueue(writer, logger), &logs
}

func queued(q *UploadQueue) []bson.D {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]bson.D(nil), q.docs...)
}

func mustAppend(t *testing.T, q *UploadQueue, d bson.D) {
	t.Helper()
	if err := q.Append(d); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentFlushesDoNotRemoveNewRecords(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var uploaded []bson.D
	var mu sync.Mutex
	writer := &fakeWriter{update: func(docs []bson.D) error {
		if documentID(docs[0]) == "first" {
			close(started)
			<-release
		}
		mu.Lock()
		uploaded = append(uploaded, docs...)
		mu.Unlock()
		return nil
	}}
	queue, _ := newTestQueue(writer)
	mustAppend(t, queue, doc("first"))

	errs := make(chan error, 2)
	go func() { errs <- queue.Flush(t.Context()) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the first flush did not start")
	}
	go func() { errs <- queue.Flush(t.Context()) }()
	mustAppend(t, queue, doc("second"))
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if want := []bson.D{doc("first"), doc("second")}; !reflect.DeepEqual(uploaded, want) {
		t.Errorf("uploaded = %v, want %v", uploaded, want)
	}
	if len(queued(queue)) != 0 {
		t.Errorf("queue = %v", queued(queue))
	}
}

func TestCloseUploadsPendingRecordsBeforeClosingTheClient(t *testing.T) {
	writer := &fakeWriter{}
	queue, _ := newTestQueue(writer)
	mustAppend(t, queue, doc("pending"))
	for range 2 {
		if err := queue.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"update ['pending']", "closed"}; !reflect.DeepEqual(writer.log(), want) {
		t.Errorf("events = %v, want %v", writer.log(), want)
	}
	if err := queue.Append(doc("late")); !errors.Is(err, ErrQueueClosed) {
		t.Errorf("Append after Close: err = %v", err)
	}
}

func TestFailedCloseKeepsRecordsAndClosesTheClient(t *testing.T) {
	failure := errors.New("connection reset")
	writer := &fakeWriter{update: func([]bson.D) error { return failure }}
	queue, _ := newTestQueue(writer)
	mustAppend(t, queue, doc("pending"))
	if err := queue.Close(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	if writer.closed != 1 {
		t.Errorf("closed = %d", writer.closed)
	}
	if want := []bson.D{doc("pending")}; !reflect.DeepEqual(queued(queue), want) {
		t.Errorf("queue = %v", queued(queue))
	}
}

func TestFlushSendsQueuedDocumentsInBatchesOf1000(t *testing.T) {
	var sizes []int
	writer := &fakeWriter{update: func(docs []bson.D) error {
		sizes = append(sizes, len(docs))
		return nil
	}}
	queue, _ := newTestQueue(writer)
	for i := range 1500 {
		mustAppend(t, queue, doc(i))
	}
	if err := queue.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sizes, []int{1000, 500}) {
		t.Errorf("batch sizes = %v", sizes)
	}
	if queue.Len() != 0 {
		t.Errorf("queue length = %d", queue.Len())
	}
}

func TestEmptyFlushDoesNotOpenAClient(t *testing.T) {
	clients := newCountingClients(t, nil)
	queue := clients.UploadQueue(closedPortURI, "test", "items")
	if err := queue.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := queue.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if connects, _ := clients.counts(); connects != 0 {
		t.Errorf("connects = %d", connects)
	}
	if queue.Collection() == nil || queue.Collection().Name() != "items" {
		t.Errorf("collection = %v", queue.Collection())
	}
}

func TestRejectedDocumentsDoNotBlockTheQueue(t *testing.T) {
	rejection := mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{
		{WriteError: mongo.WriteError{Index: 1, Code: 2, Message: "bad document"}},
	}}
	writer := &fakeWriter{update: func([]bson.D) error { return rejection }}
	queue, logs := newTestQueue(writer)
	for i := range 3 {
		mustAppend(t, queue, doc(i))
	}
	if err := queue.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if queue.Len() != 0 {
		t.Errorf("queue length = %d", queue.Len())
	}
	if !strings.Contains(logs.String(), "level=ERROR") ||
		!strings.Contains(logs.String(), "MongoDB rejected 1 documents in items: [1]") {
		t.Errorf("logs = %s", logs.String())
	}
}

func TestWriteConcernErrorsKeepTheBatchForRetry(t *testing.T) {
	failure := mongo.BulkWriteException{WriteConcernError: &mongo.WriteConcernError{Code: 64}}
	writer := &fakeWriter{update: func([]bson.D) error { return failure }}
	queue, _ := newTestQueue(writer)
	mustAppend(t, queue, doc("pending"))
	var bulkErr mongo.BulkWriteException
	if err := queue.Flush(t.Context()); !errors.As(err, &bulkErr) {
		t.Fatalf("err = %v", err)
	}
	if want := []bson.D{doc("pending")}; !reflect.DeepEqual(queued(queue), want) {
		t.Errorf("queue = %v", queued(queue))
	}
}

func TestTransientWriteErrorsKeepTheBatchForRetry(t *testing.T) {
	failure := mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{
		{WriteError: mongo.WriteError{Index: 0, Code: 2, Message: "bad document"}},
		{WriteError: mongo.WriteError{Index: 1, Code: 14031, Message: "out of disk space"}},
	}}
	writer := &fakeWriter{update: func([]bson.D) error { return failure }}
	queue, logs := newTestQueue(writer)
	mustAppend(t, queue, doc(0))
	mustAppend(t, queue, doc(1))
	var bulkErr mongo.BulkWriteException
	if err := queue.Flush(t.Context()); !errors.As(err, &bulkErr) {
		t.Fatalf("err = %v", err)
	}
	if want := []bson.D{doc(0), doc(1)}; !reflect.DeepEqual(queued(queue), want) {
		t.Errorf("queue = %v", queued(queue))
	}
	if strings.Contains(logs.String(), "rejected") {
		t.Errorf("logs = %s", logs.String())
	}
}

// lockedWriter holds each write until its context ends, like a server under
// fsyncLock.
type lockedWriter struct{ fakeWriter }

func (*lockedWriter) UpdateMany(ctx context.Context, _ []bson.D) (*mongo.BulkWriteResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestALockedServerStopsTheUploadAfterAMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := newUploadQueue(&lockedWriter{}, slog.New(slog.DiscardHandler))
		mustAppend(t, queue, doc("pending"))
		start := time.Now()
		if err := queue.Flush(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		if took := time.Since(start); took != time.Minute {
			t.Errorf("Flush took %v, want 1m", took)
		}
		if want := []bson.D{doc("pending")}; !reflect.DeepEqual(queued(queue), want) {
			t.Errorf("queue = %v", queued(queue))
		}
	})
}

func TestFullQueueDropsNewDocuments(t *testing.T) {
	writer := &fakeWriter{}
	queue, logs := newTestQueue(writer)
	queue.maxDocs = 2
	for i := range 4 {
		mustAppend(t, queue, doc(i))
	}
	if want := []bson.D{doc(0), doc(1)}; !reflect.DeepEqual(queued(queue), want) {
		t.Errorf("queue = %v", queued(queue))
	}
	if queue.Dropped() != 2 {
		t.Errorf("dropped = %d", queue.Dropped())
	}
	if got := strings.Count(logs.String(), "The items upload queue is full. Dropping new documents."); got != 1 {
		t.Errorf("full warnings = %d, logs = %s", got, logs.String())
	}
	logs.Reset()
	if err := queue.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "level=WARN") ||
		!strings.Contains(logs.String(), "The items upload queue dropped 2 documents.") {
		t.Errorf("logs = %s", logs.String())
	}
	if queue.Dropped() != 0 {
		t.Errorf("dropped = %d after flush", queue.Dropped())
	}
}

// The driver cannot encode a uint64 above the int64 range, as PyMongo could
// not encode an int above 2^63. The flush drops only those documents.
func TestUnencodableDocumentsAreDropped(t *testing.T) {
	encodeErr := errors.New("cannot encode")
	var uploaded [][]bson.D
	writer := &fakeWriter{update: func(docs []bson.D) error {
		for _, d := range docs {
			if !encodable(d) {
				return encodeErr
			}
		}
		uploaded = append(uploaded, docs)
		return nil
	}}
	queue, logs := newTestQueue(writer)
	mustAppend(t, queue, doc("a"))
	mustAppend(t, queue, bson.D{{Key: "_id", Value: "big"}, {Key: "n", Value: uint64(1) << 63}})
	mustAppend(t, queue, doc("b"))
	mustAppend(t, queue, bson.D{{Key: "_id", Value: 7}, {Key: "f", Value: func() {}}})
	if err := queue.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := [][]bson.D{{doc("a"), doc("b")}}; !reflect.DeepEqual(uploaded, want) {
		t.Errorf("uploaded = %v", uploaded)
	}
	if queue.Len() != 0 {
		t.Errorf("queue length = %d", queue.Len())
	}
	if !strings.Contains(logs.String(), "Dropped 2 documents that MongoDB cannot encode from items: ['big', 7]") {
		t.Errorf("logs = %s", logs.String())
	}
}

// An error that is not about encoding, such as a lost connection, keeps the
// batch for the next flush.
func TestOtherErrorsKeepTheBatch(t *testing.T) {
	failure := errors.New("server selection timeout")
	writer := &fakeWriter{update: func([]bson.D) error { return failure }}
	queue, _ := newTestQueue(writer)
	mustAppend(t, queue, doc("pending"))
	if err := queue.Flush(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	if queue.Len() != 1 {
		t.Errorf("queue length = %d", queue.Len())
	}
}

func TestFormatIDs(t *testing.T) {
	got := formatIDs([]any{1, "a", nil, true, "it's", int64(2)})
	if want := `[1, 'a', None, True, "it's", 2]`; got != want {
		t.Errorf("formatIDs = %s, want %s", got, want)
	}
}
