package auctionhouse

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
)

func auctionSnapshot(t *testing.T, f *fixture) {
	t.Helper()
	f.source.addActive(0, response{page: parsedPage(t, `{"lastUpdated":960000,"auctions":[{"start":930000,"uuid":"a","item_bytes":"x"}]}`)})
	f.source.ended = []response{{page: parsedPage(t, `{"lastUpdated":960000,"auctions":[{"timestamp":930000,"auction_id":"b","item_bytes":"y"}]}`)}}
}

func TestAuctionUploadsSurviveRestartDuringMongoOutage(t *testing.T) {
	f := newFixture(t, fixtureOptions{now: 1000})
	f.setCursors(900000, 900000)
	auctionSnapshot(t, f)
	f.active.flushErr = errors.New("MongoDB unavailable")
	f.ended.flushErr = f.active.flushErr
	if _, err := f.tracker.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Simulate a crash without running Close, then serve the same snapshot.
	restart := newFixture(t, fixtureOptions{db: f.db, now: 1001})
	if a, b := restart.tracker.Cursors(); a != 960000 || b != 960000 {
		t.Fatalf("unexpected cursors: %d %d", a, b)
	}
	auctionSnapshot(t, restart)
	if _, err := restart.tracker.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(restart.active.ids(), []any{"a"}) || !slices.Equal(restart.ended.ids(), []any{"b"}) {
		t.Fatalf("replayed active=%v ended=%v", restart.active.ids(), restart.ended.ids())
	}
	// Acknowledged records must not be retried on another restart.
	again := newFixture(t, fixtureOptions{db: f.db, now: 1002})
	if err := again.tracker.uploadQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if again.active.appends+again.ended.appends != 0 {
		t.Fatal("replayed acknowledged documents")
	}
}

func TestSpoolFailureKeepsBothCursors(t *testing.T) {
	f := newFixture(t, fixtureOptions{now: 1000})
	f.setCursors(900000, 900000)
	auctionSnapshot(t, f)
	if err := os.WriteFile(filepath.Dir(f.tracker.active.path), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tracker.Poll(t.Context()); err == nil {
		t.Fatal("expected a storage failure")
	}
	restart := newFixture(t, fixtureOptions{db: f.db, now: 1001})
	if a, b := restart.tracker.Cursors(); a != 900000 || b != 900000 {
		t.Fatalf("advanced cursors despite spool failure: %d %d", a, b)
	}
}

func TestSpoolReplaysFailedBatchesBeforeNewerDocuments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skypixel.db")
	sink := &fakeUploads{flushErr: errors.New("offline")}
	spool := newUploadSpool(path, ActiveCollection, sink)
	appendDoc := func(id string) {
		t.Helper()
		if err := spool.Append(bson.D{{Key: "_id", Value: id}}); err != nil {
			t.Fatal(err)
		}
	}
	appendDoc("old")
	if err := spool.checkpoint(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := spool.Flush(t.Context()); !errors.Is(err, sink.flushErr) {
		t.Fatalf("flush error %v", err)
	}
	for i := range mongostore.BatchSize + 1 {
		appendDoc(strconv.Itoa(i))
	}
	if err := spool.checkpoint(t.Context()); err != nil {
		t.Fatal(err)
	}
	sink.flushErr = nil
	if err := spool.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	ids := sink.ids()
	if len(ids) != mongostore.BatchSize+2 || ids[0] != "old" || sink.flushes != 4 {
		t.Fatalf("got %d uploads and %d flushes", len(ids), sink.flushes)
	}
	for i, id := range ids[1:] {
		if id != strconv.Itoa(i) {
			t.Fatalf("upload %d: %v", i, id)
		}
	}
}

func TestReplaySeparatesUpdatesToTheSameAuction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skypixel.db")
	spool := newUploadSpool(path, ActiveCollection, &fakeUploads{})
	for _, bid := range []int{100, 200} {
		if err := spool.Append(bson.D{{Key: "_id", Value: "auction"}, {Key: "bid", Value: bid}}); err != nil {
			t.Fatal(err)
		}
		if err := spool.checkpoint(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	sink := &fakeUploads{}
	restart := newUploadSpool(path, ActiveCollection, sink)
	if err := restart.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sink.docs) != 2 || sink.flushes != 2 {
		t.Fatalf("got %d updates in %d batches", len(sink.docs), sink.flushes)
	}
	for i, want := range []int32{100, 200} {
		if got, _ := lookup(sink.docs[i], "bid"); got != want {
			t.Fatalf("update %d: got %v, want %d", i, got, want)
		}
	}
}
