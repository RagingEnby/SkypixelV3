package mongostore

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// closedPortURI points at a port where nothing listens, as the Python tests
// do. The driver connects lazily, so creating a client does not fail.
const closedPortURI string = "mongodb://127.0.0.1:1"

// countingClients returns a client set that counts connects and disconnects.
type countingClients struct {
	*Clients
	mu          sync.Mutex
	connects    int
	disconnects int
}

func newCountingClients(t *testing.T, logs *bytes.Buffer) *countingClients {
	t.Helper()
	var logger *slog.Logger
	if logs != nil {
		logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	} else {
		logger = slog.New(slog.DiscardHandler)
	}
	counting := &countingClients{Clients: NewClients(logger)}
	counting.connect = func(uri string) (*mongo.Client, error) {
		counting.mu.Lock()
		counting.connects++
		counting.mu.Unlock()
		return connect(uri)
	}
	counting.disconnect = func(ctx context.Context, client *mongo.Client) error {
		counting.mu.Lock()
		counting.disconnects++
		counting.mu.Unlock()
		return client.Disconnect(ctx)
	}
	return counting
}

func (c *countingClients) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connects, c.disconnects
}

func TestEmptyBatchDoesNotOpenAClient(t *testing.T) {
	clients := newCountingClients(t, nil)
	collection := clients.Collection(closedPortURI, "test", "items")
	result, err := collection.UpdateMany(t.Context(), nil)
	if result != nil || err != nil {
		t.Errorf("UpdateMany(nil) = %v, %v", result, err)
	}
	if connects, _ := clients.counts(); connects != 0 {
		t.Errorf("connects = %d", connects)
	}
}

func TestUpsertKeepsIDOutOfSet(t *testing.T) {
	models, err := upsertModels([]bson.D{{{Key: "value", Value: 1}, {Key: "_id", Value: "item"}, {Key: "other", Value: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	model := models[0].(*mongo.UpdateOneModel)
	if !reflect.DeepEqual(model.Filter, bson.D{{Key: "_id", Value: "item"}}) {
		t.Errorf("filter = %v", model.Filter)
	}
	wantUpdate := bson.D{{Key: "$set", Value: bson.D{{Key: "value", Value: 1}, {Key: "other", Value: "x"}}}}
	if !reflect.DeepEqual(model.Update, wantUpdate) {
		t.Errorf("update = %v", model.Update)
	}
	if model.Upsert == nil || !*model.Upsert {
		t.Errorf("upsert = %v", model.Upsert)
	}
}

func TestUpsertNeedsAnID(t *testing.T) {
	clients := newCountingClients(t, nil)
	collection := clients.Collection(closedPortURI, "test", "items")
	if _, err := collection.UpdateMany(t.Context(), []bson.D{{{Key: "value", Value: 1}}}); !errors.Is(err, ErrMissingID) {
		t.Errorf("err = %v", err)
	}
	if connects, _ := clients.counts(); connects != 0 {
		t.Errorf("connects = %d", connects)
	}
}

func TestBulkWritesAreUnordered(t *testing.T) {
	var args options.BulkWriteOptions
	for _, set := range bulkWriteOptions().Opts {
		if err := set(&args); err != nil {
			t.Fatal(err)
		}
	}
	if args.Ordered == nil || *args.Ordered {
		t.Errorf("ordered = %v, want false", args.Ordered)
	}

	clients := newCountingClients(t, nil)
	collection := clients.Collection(closedPortURI, "test", "items")
	var written []mongo.WriteModel
	collection.bulkWrite = func(_ context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		written = models
		return &mongo.BulkWriteResult{}, nil
	}
	if _, err := collection.UpdateMany(t.Context(), []bson.D{{{Key: "_id", Value: "item"}}}); err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 {
		t.Errorf("models = %v", written)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	clients := newCountingClients(t, nil)
	collection := clients.Collection(closedPortURI, "test", "items")
	if _, err := collection.Client(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := collection.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if connects, disconnects := clients.counts(); connects != 1 || disconnects != 1 {
		t.Errorf("connects = %d, disconnects = %d", connects, disconnects)
	}
	if _, err := collection.Client(); !errors.Is(err, ErrClosed) {
		t.Errorf("Client after Close: err = %v", err)
	}
	if _, err := collection.FindOne(t.Context(), bson.D{}); !errors.Is(err, ErrClosed) {
		t.Errorf("FindOne after Close: err = %v", err)
	}
}

func TestCloseWithoutUseDoesNotOpenAClient(t *testing.T) {
	clients := newCountingClients(t, nil)
	if err := clients.Collection(closedPortURI, "test", "items").Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if connects, disconnects := clients.counts(); connects != 0 || disconnects != 0 {
		t.Errorf("connects = %d, disconnects = %d", connects, disconnects)
	}
}

func TestCollectionsShareOneClientUntilTheLastOneCloses(t *testing.T) {
	clients := newCountingClients(t, nil)
	first := clients.Collection(closedPortURI, "test", "one")
	second := clients.Collection(closedPortURI, "test", "two")
	firstClient, err := first.Client()
	if err != nil {
		t.Fatal(err)
	}
	secondClient, err := second.Client()
	if err != nil {
		t.Fatal(err)
	}
	if firstClient != secondClient {
		t.Error("the collections have different clients")
	}
	if connects, _ := clients.counts(); connects != 1 {
		t.Errorf("connects = %d", connects)
	}
	if err := first.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, disconnects := clients.counts(); disconnects != 0 || clients.Len() != 1 {
		t.Errorf("disconnects = %d after the first close", disconnects)
	}
	if err := second.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, disconnects := clients.counts(); disconnects != 1 || clients.Len() != 0 {
		t.Errorf("disconnects = %d after the last close", disconnects)
	}
}

func TestDifferentURIsGetDifferentClients(t *testing.T) {
	clients := newCountingClients(t, nil)
	first, err := clients.Collection(closedPortURI, "test", "one").Client()
	if err != nil {
		t.Fatal(err)
	}
	second, err := clients.Collection("mongodb://127.0.0.1:2", "test", "one").Client()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || clients.Len() != 2 {
		t.Errorf("clients = %d", clients.Len())
	}
}

func TestMissingURIIsAnError(t *testing.T) {
	clients := newCountingClients(t, nil)
	collection := clients.Collection("", "test", "items")
	if _, err := collection.Client(); !errors.Is(err, ErrNoURI) {
		t.Errorf("err = %v", err)
	}
	if _, err := collection.CountDocuments(t.Context(), bson.D{}); !errors.Is(err, ErrNoURI) {
		t.Errorf("CountDocuments err = %v", err)
	}
}

func TestInvalidURIIsAnError(t *testing.T) {
	clients := newCountingClients(t, nil)
	if _, err := clients.Collection("not a uri", "test", "items").Client(); err == nil {
		t.Error("an invalid URI was accepted")
	}
	if clients.Len() != 0 {
		t.Errorf("clients = %d", clients.Len())
	}
}

func TestSearchRejectsALimitBelowOne(t *testing.T) {
	clients := newCountingClients(t, nil)
	collection := clients.Collection(closedPortURI, "test", "items")
	for _, limit := range []int{0, -1} {
		if _, err := collection.Search(t.Context(), bson.D{}, nil, limit); !errors.Is(err, ErrSearchLimit) {
			t.Errorf("limit %d: err = %v", limit, err)
		}
	}
	if connects, _ := clients.counts(); connects != 0 {
		t.Errorf("connects = %d", connects)
	}
}

// Python: test_reads_stop_after_the_time_limit. Every read sends maxTimeMS.
func TestReadsStopAfterTheTimeLimit(t *testing.T) {
	filter := bson.D{{Key: "itemId", Value: "CAKE_SOUL"}}
	sort := bson.D{{Key: "extraAttributes.captured_date", Value: -1}, {Key: "_id", Value: 1}}
	tests := []struct {
		name    string
		command bson.D
		want    bson.D
	}{
		{
			"find",
			findCommand("items", filter, FindOptions{}),
			bson.D{{Key: "find", Value: "items"}, {Key: "filter", Value: filter}, {Key: "maxTimeMS", Value: int64(30_000)}},
		},
		{
			"find with options",
			findCommand("items", filter, FindOptions{Projection: bson.D{{Key: "_id", Value: 1}}, Sort: sort, Skip: 3, Limit: 1}),
			bson.D{
				{Key: "find", Value: "items"}, {Key: "filter", Value: filter}, {Key: "sort", Value: sort},
				{Key: "projection", Value: bson.D{{Key: "_id", Value: 1}}}, {Key: "skip", Value: int64(3)},
				{Key: "limit", Value: int64(1)}, {Key: "maxTimeMS", Value: int64(30_000)},
			},
		},
		{
			"find without a filter",
			findCommand("items", nil, FindOptions{}),
			bson.D{{Key: "find", Value: "items"}, {Key: "filter", Value: bson.D{}}, {Key: "maxTimeMS", Value: int64(30_000)}},
		},
		{
			"find one",
			findOneCommand("items", filter),
			bson.D{
				{Key: "find", Value: "items"}, {Key: "filter", Value: filter}, {Key: "limit", Value: int64(1)},
				{Key: "singleBatch", Value: true}, {Key: "maxTimeMS", Value: int64(30_000)},
			},
		},
		{
			"count",
			aggregateCommand("items", countPipeline(filter)),
			bson.D{
				{Key: "aggregate", Value: "items"},
				{Key: "pipeline", Value: mongo.Pipeline{
					{{Key: "$match", Value: filter}},
					{{Key: "$group", Value: bson.D{{Key: "_id", Value: 1}, {Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}}}}},
				}},
				{Key: "cursor", Value: bson.D{}},
				{Key: "maxTimeMS", Value: int64(30_000)},
			},
		},
	}
	for _, test := range tests {
		if !reflect.DeepEqual(test.command, test.want) {
			t.Errorf("%s: command = %v, want %v", test.name, test.command, test.want)
		}
	}
	if QueryTimeLimitMS != 30_000 {
		t.Errorf("QueryTimeLimitMS = %d", QueryTimeLimitMS)
	}
}
