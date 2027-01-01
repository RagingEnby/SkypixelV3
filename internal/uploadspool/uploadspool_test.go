package uploadspool

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
)

var errOffline error = errors.New("offline")

// fakeSink keeps its queue after a failed Flush, like mongostore.UploadQueue.
type fakeSink struct {
	mu      sync.Mutex
	queue   []bson.D
	batches [][]bson.D
	err     error
	// hang makes Flush wait until its context ends, like a locked server.
	hang    bool
	flushes int
	closes  int
}

func (f *fakeSink) Append(doc bson.D) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, doc)
	return nil
}

func (f *fakeSink) Flush(ctx context.Context) error {
	f.mu.Lock()
	f.flushes++
	hang := f.hang
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if len(f.queue) > 0 {
		f.batches = append(f.batches, f.queue)
		f.queue = nil
	}
	return nil
}

func (f *fakeSink) Close(ctx context.Context) error {
	f.mu.Lock()
	f.closes++
	f.mu.Unlock()
	return f.Flush(ctx)
}

func (f *fakeSink) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// uploaded returns the _id of every uploaded document, in order.
func (f *fakeSink) uploaded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, batch := range f.batches {
		for _, doc := range batch {
			ids = append(ids, doc[0].Value.(string))
		}
	}
	return ids
}

func newTestSpool(t *testing.T, dir string, sink Sink) (*Spool, *logtest.Recorder) {
	t.Helper()
	recorder, logger := logtest.New()
	spool := New(dir, "SkyBlock", "auctions", sink, logger)
	t.Cleanup(spool.cancel)
	return spool, recorder
}

func add(t *testing.T, spool *Spool, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := spool.Append(bson.D{{Key: "_id", Value: id}}); err != nil {
			t.Fatal(err)
		}
	}
}

// flush runs Flush and waits for its background upload.
func flush(t *testing.T, spool *Spool) {
	t.Helper()
	if err := spool.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	wait(spool)
}

func wait(spool *Spool) {
	spool.mu.Lock()
	sender := spool.sender
	spool.mu.Unlock()
	if sender != nil {
		<-sender
	}
}

func TestUploadsSurviveARestartDuringAnOutage(t *testing.T) {
	dir := t.TempDir()
	offline := &fakeSink{err: errOffline}
	spool, _ := newTestSpool(t, dir, offline)
	add(t, spool, "a", "b")
	// A crash does not run Close.
	flush(t, spool)

	sink := &fakeSink{}
	restarted, _ := newTestSpool(t, dir, sink)
	flush(t, restarted)
	if got := sink.uploaded(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("uploaded %v after the restart", got)
	}

	// Rows that MongoDB took must not be sent again.
	again := &fakeSink{}
	third, _ := newTestSpool(t, dir, again)
	flush(t, third)
	if again.flushes != 0 {
		t.Fatal("sent uploaded rows again")
	}
}

func TestFlushDoesNotWaitForALockedServer(t *testing.T) {
	sink := &fakeSink{hang: true}
	spool, _ := newTestSpool(t, t.TempDir(), sink)
	add(t, spool, "a")
	done := make(chan error, 1)
	go func() {
		// The second call finds the first upload still running.
		done <- errors.Join(spool.Flush(t.Context()), spool.Flush(t.Context()))
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Flush waited for the server")
	}
}

func TestFailedBatchesGoOutBeforeNewerDocuments(t *testing.T) {
	sink := &fakeSink{err: errOffline}
	spool, _ := newTestSpool(t, t.TempDir(), sink)
	add(t, spool, "old")
	flush(t, spool)
	want := []string{"old"}
	for i := range mongostore.BatchSize + 1 {
		want = append(want, strconv.Itoa(i))
	}
	add(t, spool, want[1:]...)
	sink.set(nil)
	flush(t, spool)
	if got := sink.uploaded(); !slices.Equal(got, want) {
		t.Fatalf("uploaded %d documents out of order, want %d", len(got), len(want))
	}
	if len(sink.batches) != 3 {
		t.Fatalf("%d batches, want 3", len(sink.batches))
	}
}

func TestUpdatesToOneDocumentGoInSeparateBatches(t *testing.T) {
	sink := &fakeSink{}
	spool, _ := newTestSpool(t, t.TempDir(), sink)
	for _, bid := range []int32{100, 200} {
		if err := spool.Append(bson.D{{Key: "_id", Value: "auction"}, {Key: "bid", Value: bid}}); err != nil {
			t.Fatal(err)
		}
	}
	flush(t, spool)
	if len(sink.batches) != 2 {
		t.Fatalf("%d batches, want 2", len(sink.batches))
	}
	for i, want := range []int32{100, 200} {
		if got := sink.batches[i][0][1].Value; got != want {
			t.Errorf("batch %d: bid %v, want %d", i, got, want)
		}
	}
}

func TestAFailedDeleteDoesNotSendTheRowsAgain(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{}
	spool, logs := newTestSpool(t, dir, sink)
	add(t, spool, "a")
	if err := spool.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	db, err := spool.open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER full BEFORE DELETE ON uploads BEGIN SELECT RAISE(ABORT, 'disk is full'); END"); err != nil {
		t.Fatal(err)
	}
	flush(t, spool)
	if got := logs.Messages(slog.LevelError); len(got) != 1 {
		t.Fatalf("errors %q, want one", got)
	}
	if _, err := db.Exec("DROP TRIGGER full"); err != nil {
		t.Fatal(err)
	}
	add(t, spool, "b")
	flush(t, spool)
	if got := sink.uploaded(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("uploaded %v", got)
	}
}

func TestAnOutageIsLoggedOnce(t *testing.T) {
	sink := &fakeSink{err: errOffline}
	spool, logs := newTestSpool(t, t.TempDir(), sink)
	add(t, spool, "a")
	for range 3 {
		flush(t, spool)
	}
	if got := logs.Messages(slog.LevelError); !slices.Equal(got, []string{"Cannot upload to auctions. The documents stay queued."}) {
		t.Fatalf("errors %q", got)
	}
	logs.Reset()
	sink.set(nil)
	flush(t, spool)
	if got := logs.Messages(slog.LevelInfo); !slices.Equal(got, []string{"Uploads to auctions work again."}) {
		t.Fatalf("info %q", got)
	}
}

func TestSaveFailureIsReturned(t *testing.T) {
	dir := t.TempDir()
	// A file where the folder should be.
	if err := os.WriteFile(filepath.Join(dir, "upload-spool"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	spool, _ := newTestSpool(t, dir, &fakeSink{})
	add(t, spool, "a")
	if err := spool.Save(t.Context()); err == nil {
		t.Fatal("no error")
	}
}

func TestUnencodableDocumentIsDropped(t *testing.T) {
	sink := &fakeSink{}
	spool, logs := newTestSpool(t, t.TempDir(), sink)
	if err := spool.Append(bson.D{{Key: "_id", Value: "bad"}, {Key: "n", Value: uint64(math.MaxUint64)}}); err != nil {
		t.Fatal(err)
	}
	add(t, spool, "good")
	flush(t, spool)
	if got := sink.uploaded(); !slices.Equal(got, []string{"good"}) {
		t.Fatalf("uploaded %v", got)
	}
	if got := logs.Messages(slog.LevelError); len(got) != 1 {
		t.Fatalf("errors %q, want one", got)
	}
}

func TestCloseSavesUnsavedDocumentsAndGivesUpOnALockedServer(t *testing.T) {
	dir := t.TempDir()
	sink := &fakeSink{hang: true}
	spool, logs := newTestSpool(t, dir, sink)
	spool.closeTimeout = 20 * time.Millisecond
	add(t, spool, "a")
	if err := spool.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	add(t, spool, "b")
	for range 2 {
		if err := spool.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if sink.closes != 1 {
		t.Errorf("closed the sink %d times", sink.closes)
	}
	if got := logs.Messages(slog.LevelWarn); len(got) != 1 {
		t.Errorf("warnings %q, want one", got)
	}
	if got := logs.Messages(slog.LevelError); len(got) != 0 {
		t.Errorf("errors %q", got)
	}
	if err := spool.Append(bson.D{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Append after Close: %v", err)
	}
	if err := spool.Flush(t.Context()); !errors.Is(err, ErrClosed) {
		t.Errorf("Flush after Close: %v", err)
	}

	next := &fakeSink{}
	restarted, _ := newTestSpool(t, dir, next)
	flush(t, restarted)
	if got := next.uploaded(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("uploaded %v after the restart", got)
	}
}

func TestCloseTimeoutIsTenSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &fakeSink{hang: true}
		recorder, logger := logtest.New()
		spool := New(t.TempDir(), "SkyBlock", "auctions", sink, logger)
		add(t, spool, "a")
		start := time.Now()
		if err := spool.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("Close took %v, want 10s", took)
		}
		if got := recorder.Messages(slog.LevelWarn); len(got) != 1 {
			t.Errorf("warnings %q, want one", got)
		}
	})
}
