// Package mongostore is the MongoDB layer: collections that share one client
// per URI, an upload queue that upserts documents in batches, and the item
// repository behind the item database commands.
package mongostore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

const (
	// QueryTimeLimitMS stops a read on the server after 30 seconds. A slow
	// search would otherwise keep running after Discord gave up on the command.
	QueryTimeLimitMS int64 = 30_000
	// ServerSelectionTimeout is how long an operation waits for a usable server.
	ServerSelectionTimeout time.Duration = 10 * time.Second
)

var (
	// ErrClosed is returned by a collection after Close.
	ErrClosed = errors.New("the database collection has shut down")
	// ErrNoURI is returned when a collection is used without a MongoDB URI.
	ErrNoURI = errors.New("set SKYPIXEL_MONGODB_URI")
	// ErrSearchLimit is returned by Search for a limit below one.
	ErrSearchLimit = errors.New("the search limit must be positive")
	// ErrMissingID is returned by UpdateMany for a document without an _id.
	// Python raised KeyError here.
	ErrMissingID = errors.New("a document to upsert has no _id")
)

// Clients hands out one MongoDB client per URI. Each client keeps its own
// connection pool and monitor goroutines, so the collections share one
// instead of opening one each. A client is closed when the last collection
// that uses it closes. Create one with NewClients and share it.
type Clients struct {
	mu      sync.Mutex
	entries map[string]*sharedClient
	logger  *slog.Logger
	// connect and disconnect are replaced in tests.
	connect    func(uri string) (*mongo.Client, error)
	disconnect func(ctx context.Context, client *mongo.Client) error
}

type sharedClient struct {
	client *mongo.Client
	users  int
}

// NewClients returns an empty client set.
func NewClients(logger *slog.Logger) *Clients {
	if logger == nil {
		logger = slog.Default()
	}
	return &Clients{
		entries:    make(map[string]*sharedClient),
		logger:     logger.With("component", "mongo"),
		connect:    connect,
		disconnect: func(ctx context.Context, client *mongo.Client) error { return client.Disconnect(ctx) },
	}
}

// connect creates a client. The driver connects in the background, so this
// does not wait for the server.
func connect(uri string) (*mongo.Client, error) {
	return mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(ServerSelectionTimeout))
}

func (p *Clients) acquire(uri string) (*mongo.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[uri]
	if !ok {
		client, err := p.connect(uri)
		if err != nil {
			return nil, fmt.Errorf("open the MongoDB client: %w", err)
		}
		entry = &sharedClient{client: client}
		p.entries[uri] = entry
	}
	entry.users++
	return entry.client, nil
}

func (p *Clients) release(ctx context.Context, uri string) error {
	p.mu.Lock()
	entry, ok := p.entries[uri]
	if !ok {
		p.mu.Unlock()
		return nil
	}
	entry.users--
	if entry.users > 0 {
		p.mu.Unlock()
		return nil
	}
	delete(p.entries, uri)
	p.mu.Unlock()
	return p.disconnect(ctx, entry.client)
}

// Len returns the number of open clients.
func (p *Clients) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// Collection opens the shared MongoDB client when it is first used. It is
// safe for concurrent use.
type Collection struct {
	clients *Clients
	uri     string
	dbName  string
	name    string
	logger  *slog.Logger

	mu     sync.Mutex
	client *mongo.Client
	closed bool
	// bulkWrite is replaced in tests.
	bulkWrite func(ctx context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error)
}

// Collection returns a collection that uses the shared client for uri. It
// does not connect until the first operation.
func (p *Clients) Collection(uri, db, collection string) *Collection {
	c := &Collection{clients: p, uri: uri, dbName: db, name: collection, logger: p.logger}
	c.bulkWrite = c.unorderedBulkWrite
	return c
}

// Name returns the collection name.
func (c *Collection) Name() string { return c.name }

// DBName returns the database name.
func (c *Collection) DBName() string { return c.dbName }

// Client returns the shared client and opens it on first use.
func (c *Collection) Client() (*mongo.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	if c.client == nil {
		if c.uri == "" {
			return nil, ErrNoURI
		}
		client, err := c.clients.acquire(c.uri)
		if err != nil {
			return nil, err
		}
		c.client = client
	}
	return c.client, nil
}

// Database returns the driver's database handle.
func (c *Collection) Database() (*mongo.Database, error) {
	client, err := c.Client()
	if err != nil {
		return nil, err
	}
	return client.Database(c.dbName), nil
}

// Collection returns the driver's collection handle.
func (c *Collection) Collection() (*mongo.Collection, error) {
	db, err := c.Database()
	if err != nil {
		return nil, err
	}
	return db.Collection(c.name), nil
}

// FindOptions are the cursor options the bot uses. Zero values are left out.
type FindOptions struct {
	// Projection is a projection document, or nil for whole documents.
	Projection any
	// Sort is the sort document. It is ordered, so it is a bson.D.
	Sort bson.D
	Skip int64
	// Limit is the most documents to return. Zero means no limit.
	Limit int64
}

// The driver omits maxTimeMS from find and aggregate commands, so the reads
// below send the commands themselves, as PyMongo did with max_time_ms.

func findCommand(collection string, filter any, opts FindOptions) bson.D {
	if filter == nil {
		filter = bson.D{}
	}
	command := bson.D{{Key: "find", Value: collection}, {Key: "filter", Value: filter}}
	if opts.Sort != nil {
		command = append(command, bson.E{Key: "sort", Value: opts.Sort})
	}
	if opts.Projection != nil {
		command = append(command, bson.E{Key: "projection", Value: opts.Projection})
	}
	if opts.Skip != 0 {
		command = append(command, bson.E{Key: "skip", Value: opts.Skip})
	}
	if opts.Limit != 0 {
		command = append(command, bson.E{Key: "limit", Value: opts.Limit})
	}
	return append(command, bson.E{Key: "maxTimeMS", Value: QueryTimeLimitMS})
}

// findOneCommand is the command PyMongo sends for find_one: a find with
// limit 1 in a single batch.
func findOneCommand(collection string, filter any) bson.D {
	if filter == nil {
		filter = bson.D{}
	}
	return bson.D{
		{Key: "find", Value: collection},
		{Key: "filter", Value: filter},
		{Key: "limit", Value: int64(1)},
		{Key: "singleBatch", Value: true},
		{Key: "maxTimeMS", Value: QueryTimeLimitMS},
	}
}

func aggregateCommand(collection string, pipeline any) bson.D {
	return bson.D{
		{Key: "aggregate", Value: collection},
		{Key: "pipeline", Value: pipeline},
		{Key: "cursor", Value: bson.D{}},
		{Key: "maxTimeMS", Value: QueryTimeLimitMS},
	}
}

// countPipeline is the pipeline PyMongo's count_documents runs.
func countPipeline(filter any) mongo.Pipeline {
	if filter == nil {
		filter = bson.D{}
	}
	return mongo.Pipeline{
		{{Key: "$match", Value: filter}},
		{{Key: "$group", Value: bson.D{{Key: "_id", Value: 1}, {Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}}}}},
	}
}

func (c *Collection) runCursor(ctx context.Context, command bson.D) (*mongo.Cursor, error) {
	db, err := c.Database()
	if err != nil {
		return nil, err
	}
	return db.RunCommandCursor(ctx, command)
}

// Find returns a cursor over the documents that match filter. The server
// stops the query after QueryTimeLimitMS. The caller closes the cursor.
func (c *Collection) Find(ctx context.Context, filter any, opts FindOptions) (*mongo.Cursor, error) {
	return c.runCursor(ctx, findCommand(c.name, filter, opts))
}

// FindOne returns the first document that matches filter, or nil when none
// does.
func (c *Collection) FindOne(ctx context.Context, filter any) (types.Document, error) {
	cursor, err := c.runCursor(ctx, findOneCommand(c.name, filter))
	if err != nil {
		return nil, err
	}
	defer closeCursor(cursor)
	if !cursor.Next(ctx) {
		return nil, cursor.Err()
	}
	var doc types.Document
	if err := cursor.Decode(&doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// CountDocuments counts the documents that match filter.
func (c *Collection) CountDocuments(ctx context.Context, filter any) (int64, error) {
	cursor, err := c.runCursor(ctx, aggregateCommand(c.name, countPipeline(filter)))
	if err != nil {
		return 0, err
	}
	defer closeCursor(cursor)
	if !cursor.Next(ctx) {
		return 0, cursor.Err()
	}
	var result struct {
		N int64 `bson:"n"`
	}
	if err := cursor.Decode(&result); err != nil {
		return 0, err
	}
	return result.N, nil
}

// Aggregate runs pipeline and returns a cursor over its results. The caller
// closes the cursor.
func (c *Collection) Aggregate(ctx context.Context, pipeline any) (*mongo.Cursor, error) {
	return c.runCursor(ctx, aggregateCommand(c.name, pipeline))
}

// Search returns up to limit documents that match query.
func (c *Collection) Search(ctx context.Context, query, projection any, limit int) ([]types.Document, error) {
	if limit < 1 {
		return nil, ErrSearchLimit
	}
	cursor, err := c.Find(ctx, query, FindOptions{Projection: projection, Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	defer closeCursor(cursor)
	docs := make([]types.Document, 0, min(limit, 64))
	for len(docs) < limit && cursor.Next(ctx) {
		var doc types.Document
		if err := cursor.Decode(&doc); err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	return docs, cursor.Err()
}

// closeCursor closes a cursor with its own short context, so a cancelled
// caller still frees the server cursor.
func closeCursor(cursor *mongo.Cursor) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = cursor.Close(ctx)
}

// BulkWrite runs the write models unordered.
func (c *Collection) BulkWrite(ctx context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
	return c.bulkWrite(ctx, models)
}

func (c *Collection) unorderedBulkWrite(
	ctx context.Context, models []mongo.WriteModel,
) (*mongo.BulkWriteResult, error) {
	collection, err := c.Collection()
	if err != nil {
		return nil, err
	}
	return collection.BulkWrite(ctx, models, bulkWriteOptions())
}

// bulkWriteOptions makes writes unordered, so MongoDB writes every document
// it does not reject.
func bulkWriteOptions() *options.BulkWriteOptionsBuilder {
	return options.BulkWrite().SetOrdered(false)
}

// upsertModels turns each document into an upsert by _id that sets every
// other field. MongoDB applies $set fields in name order, so a new document
// has its fields sorted, as it did with PyMongo.
func upsertModels(docs []bson.D) ([]mongo.WriteModel, error) {
	models := make([]mongo.WriteModel, 0, len(docs))
	for _, doc := range docs {
		var id any
		hasID := false
		fields := make(bson.D, 0, len(doc))
		for _, field := range doc {
			if field.Key == "_id" {
				id, hasID = field.Value, true
				continue
			}
			fields = append(fields, field)
		}
		if !hasID {
			return nil, ErrMissingID
		}
		models = append(models, mongo.NewUpdateOneModel().
			SetFilter(bson.D{{Key: "_id", Value: id}}).
			SetUpdate(bson.D{{Key: "$set", Value: fields}}).
			SetUpsert(true))
	}
	return models, nil
}

// UpdateMany upserts the documents by _id in one unordered bulk write. It
// returns nil and does not open the client when docs is empty.
func (c *Collection) UpdateMany(ctx context.Context, docs []bson.D) (*mongo.BulkWriteResult, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	models, err := upsertModels(docs)
	if err != nil {
		return nil, err
	}
	return c.BulkWrite(ctx, models)
}

// Close releases the shared client. Later calls do nothing, and the
// collection cannot be used again.
func (c *Collection) Close(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	client := c.client
	c.client = nil
	c.mu.Unlock()
	var err error
	if client != nil {
		err = c.clients.release(ctx, c.uri)
	}
	c.logger.Debug(fmt.Sprintf("Closed %s.%s", c.dbName, c.name))
	return err
}
