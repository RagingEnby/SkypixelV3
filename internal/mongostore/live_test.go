package mongostore

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// liveURI returns SKYPIXEL_TEST_MONGODB_URI, or skips the test. Never point
// it at the production database: the tests write and drop a database.
func liveURI(t *testing.T) string {
	t.Helper()
	uri := os.Getenv("SKYPIXEL_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set SKYPIXEL_TEST_MONGODB_URI to run tests against a live MongoDB")
	}
	return uri
}

// liveDatabase returns a database name that is unique to this test and drops
// the database when the test ends.
func liveDatabase(t *testing.T, clients *Clients, uri string) string {
	t.Helper()
	name := fmt.Sprintf("skypixel_go_test_%d", time.Now().UnixNano())
	admin := clients.Collection(uri, name, "cleanup")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if db, err := admin.Database(); err == nil {
			_ = db.Drop(ctx)
		}
		_ = admin.Close(ctx)
	})
	return name
}

func TestLiveUploadAndRead(t *testing.T) {
	uri := liveURI(t)
	clients := newCountingClients(t, nil)
	dbName := liveDatabase(t, clients.Clients, uri)
	ctx := t.Context()

	queue := clients.UploadQueue(uri, dbName, "auctions")
	for i := range 5 {
		if err := queue.Append(bson.D{
			{Key: "zeta", Value: i}, {Key: "_id", Value: fmt.Sprintf("auction-%d", i)}, {Key: "alpha", Value: "x"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// A second upsert changes and adds fields without touching the others.
	if err := queue.Append(bson.D{{Key: "_id", Value: "auction-0"}, {Key: "alpha", Value: "y"}, {Key: "new", Value: true}}); err != nil {
		t.Fatal(err)
	}
	if err := queue.Close(ctx); err != nil {
		t.Fatal(err)
	}

	reader := clients.Collection(uri, dbName, "auctions")
	defer reader.Close(context.Background())
	count, err := reader.CountDocuments(ctx, bson.D{})
	if err != nil || count != 5 {
		t.Fatalf("count = %d, %v", count, err)
	}
	if count, err := reader.CountDocuments(ctx, bson.D{{Key: "zeta", Value: bson.D{{Key: "$gte", Value: 3}}}}); err != nil || count != 2 {
		t.Errorf("filtered count = %d, %v", count, err)
	}
	if count, err := reader.CountDocuments(ctx, bson.D{{Key: "zeta", Value: 99}}); err != nil || count != 0 {
		t.Errorf("empty count = %d, %v", count, err)
	}

	item, err := reader.FindOne(ctx, bson.D{{Key: "_id", Value: "auction-0"}})
	if err != nil {
		t.Fatal(err)
	}
	want := types.Document{"_id": "auction-0", "zeta": int32(0), "alpha": "y", "new": true}
	if !reflect.DeepEqual(item, want) {
		t.Errorf("item = %v, want %v", item, want)
	}
	if missing, err := reader.FindOne(ctx, bson.D{{Key: "_id", Value: "none"}}); missing != nil || err != nil {
		t.Errorf("missing item = %v, %v", missing, err)
	}

	// MongoDB applies $set fields in name order, so a new document has _id
	// first and then its fields sorted, as with PyMongo.
	collection, err := reader.Collection()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := collection.FindOne(ctx, bson.D{{Key: "_id", Value: "auction-1"}}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	elements, err := raw.Elements()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, element := range elements {
		keys = append(keys, element.Key())
	}
	if strings.Join(keys, ",") != "_id,alpha,zeta" {
		t.Errorf("field order = %v", keys)
	}

	results, err := reader.Search(ctx, bson.D{}, bson.D{{Key: "zeta", Value: 1}}, 2)
	if err != nil || len(results) != 2 {
		t.Fatalf("search = %v, %v", results, err)
	}
	if _, ok := results[0]["alpha"]; ok {
		t.Errorf("the projection was ignored: %v", results[0])
	}

	cursor, err := reader.Find(ctx, bson.D{}, FindOptions{
		Sort: bson.D{{Key: "zeta", Value: -1}, {Key: "_id", Value: 1}}, Skip: 1, Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var page []types.Document
	if err := cursor.All(ctx, &page); err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0]["_id"] != "auction-3" {
		t.Errorf("page = %v", page)
	}
}

func TestLiveRejectedAndUnencodableDocuments(t *testing.T) {
	uri := liveURI(t)
	clients := newCountingClients(t, nil)
	dbName := liveDatabase(t, clients.Clients, uri)
	ctx := t.Context()

	var logs bytes.Buffer
	queue := clients.UploadQueue(uri, dbName, "items")
	queue.logger = newCountingClients(t, &logs).logger
	docs := []bson.D{
		{{Key: "_id", Value: "good-1"}, {Key: "v", Value: 1}},
		{{Key: "_id", Value: "big"}, {Key: "v", Value: uint64(1) << 63}},
		{{Key: "_id", Value: "good-2"}, {Key: "v", Value: 2}},
	}
	for _, d := range docs {
		if err := queue.Append(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "Dropped 1 documents that MongoDB cannot encode from items: ['big']") {
		t.Errorf("logs = %s", logs.String())
	}

	// The server rejects an array _id. The batch is unordered, so the other
	// documents are still written.
	logs.Reset()
	for _, d := range []bson.D{
		{{Key: "_id", Value: "good-3"}, {Key: "v", Value: 3}},
		{{Key: "_id", Value: bson.A{1, 2}}, {Key: "v", Value: 0}},
		{{Key: "_id", Value: "good-4"}, {Key: "v", Value: 4}},
	} {
		if err := queue.Append(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if queue.Len() != 0 || !strings.Contains(logs.String(), "MongoDB rejected 1 documents in items: [[1 2]]") {
		t.Errorf("queue length = %d, logs = %s", queue.Len(), logs.String())
	}
	if err := queue.Close(ctx); err != nil {
		t.Fatal(err)
	}

	reader := clients.Collection(uri, dbName, "items")
	defer reader.Close(context.Background())
	count, err := reader.CountDocuments(ctx, bson.D{})
	if err != nil || count != 4 {
		t.Errorf("count = %d, %v, want the four good documents", count, err)
	}
}

func TestLiveItemRepository(t *testing.T) {
	uri := liveURI(t)
	clients := newCountingClients(t, nil)
	dbName := liveDatabase(t, clients.Clients, uri)
	ctx := t.Context()

	repo := clients.ItemRepository(uri)
	repo.dbName = dbName
	defer repo.Close(context.Background())
	souls := []struct{ id, player string }{
		{"s1", "§b[MVP§c+§b] Alpha"},
		{"s2", "§b[MVP§c+§b] Beta"},
		{"s3", "§7Gamma"},
		{"s4", "§a[VIP] Delta"},
		{"s5", "§b[MVP§c+§b] Eps"},
	}
	var docs []bson.D
	for _, soul := range souls {
		docs = append(docs, bson.D{
			{Key: "_id", Value: soul.id}, {Key: "itemId", Value: "CAKE_SOUL"},
			{Key: "extraAttributes", Value: bson.D{{Key: "captured_player", Value: soul.player}}},
		})
	}
	docs = append(docs, bson.D{{Key: "_id", Value: "other"}, {Key: "itemId", Value: "DIRT"}})
	if _, err := repo.UpdateMany(ctx, docs); err != nil {
		t.Fatal(err)
	}

	ranks, err := repo.SearchSouls(ctx, bson.D{{Key: "itemId", Value: "CAKE_SOUL"}})
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int64)
	for _, rank := range ranks {
		counts[rank.Rank] = rank.Count
	}
	if want := map[string]int64{"[MVP+]": 3, "NON": 1, "[VIP]": 1}; !reflect.DeepEqual(counts, want) {
		t.Errorf("ranks = %v", ranks)
	}
	if none, err := repo.SearchSouls(ctx, bson.D{{Key: "itemId", Value: "NOTHING"}}); none != nil || err != nil {
		t.Errorf("empty search = %v, %v", none, err)
	}

	item, err := repo.GetItem(ctx, "s3")
	if err != nil || item["_id"] != "s3" {
		t.Fatalf("item = %v, %v", item, err)
	}
	if !reflect.DeepEqual(repo.CachedUUIDs(), []string{"s3"}) {
		t.Errorf("cache = %v", repo.CachedUUIDs())
	}
	if missing, err := repo.GetItem(ctx, "missing"); missing != nil || err != nil {
		t.Errorf("missing = %v, %v", missing, err)
	}
}
