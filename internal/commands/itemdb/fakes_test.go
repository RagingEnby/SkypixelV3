package itemdb

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// fakeDB is an item database in memory. Each func field, when set, answers
// that call.
type fakeDB struct {
	mu          sync.Mutex
	searches    []any
	cached      []types.Document
	soulQueries []any
	findOnes    []any
	finds       []mongostore.FindOptions

	search      func(query any, limit int) ([]types.Document, error)
	getItem     func(uuid string) (types.Document, error)
	searchSouls func(query any) ([]mongostore.SoulRank, error)
	findOne     func(filter any) (types.Document, error)
	find        func(filter any, opts mongostore.FindOptions) ([]types.Document, error)
}

func (f *fakeDB) Search(_ context.Context, query, _ any, limit int) ([]types.Document, error) {
	f.mu.Lock()
	f.searches = append(f.searches, query)
	f.mu.Unlock()
	if f.search == nil {
		return nil, nil
	}
	return f.search(query, limit)
}

func (f *fakeDB) CacheItems(items []types.Document) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cached = append(f.cached, items...)
}

func (f *fakeDB) GetItem(_ context.Context, uuid string) (types.Document, error) {
	if f.getItem == nil {
		return nil, nil
	}
	return f.getItem(uuid)
}

func (f *fakeDB) SearchSouls(_ context.Context, query any) ([]mongostore.SoulRank, error) {
	f.mu.Lock()
	f.soulQueries = append(f.soulQueries, query)
	f.mu.Unlock()
	if f.searchSouls == nil {
		return nil, nil
	}
	return f.searchSouls(query)
}

func (f *fakeDB) FindOne(_ context.Context, filter any) (types.Document, error) {
	f.mu.Lock()
	f.findOnes = append(f.findOnes, filter)
	f.mu.Unlock()
	if f.findOne == nil {
		return nil, nil
	}
	return f.findOne(filter)
}

func (f *fakeDB) Find(_ context.Context, filter any, opts mongostore.FindOptions) (*mongo.Cursor, error) {
	f.mu.Lock()
	f.finds = append(f.finds, opts)
	f.mu.Unlock()
	var docs []types.Document
	if f.find != nil {
		var err error
		if docs, err = f.find(filter, opts); err != nil {
			return nil, err
		}
	}
	list := make([]any, len(docs))
	for i, doc := range docs {
		list[i] = doc
	}
	return mongo.NewCursorFromDocuments(list, nil, nil)
}

func (f *fakeDB) searchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.searches)
}

// fakePlayers answers Bulk from a map of UUID to name, or with err.
type fakePlayers struct {
	names map[string]string
	err   error
}

func (f fakePlayers) Bulk(_ context.Context, identifiers []string) (map[string]*mojang.Player, error) {
	if f.err != nil {
		return nil, f.err
	}
	players := map[string]*mojang.Player{}
	for _, uuid := range identifiers {
		if name, ok := f.names[uuid]; ok {
			players[uuid] = &mojang.Player{Name: name, ID: uuid, LastUpdated: time.Now()}
		}
	}
	return players, nil
}

// fakeInter is an interaction that records what the code sent.
type fakeInter struct {
	mu       sync.Mutex
	userID   int64
	done     bool
	defers   []bot.DeferOptions
	messages []*discordgo.InteractionResponseData
	sends    []bot.Message
	edits    []bot.Message
	// onDefer runs after each Defer.
	onDefer func()
}

func (f *fakeInter) ResponseDone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.done
}

func (f *fakeInter) SendMessage(_ context.Context, data *discordgo.InteractionResponseData) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done {
		return bot.ErrAlreadyResponded
	}
	f.done = true
	f.messages = append(f.messages, data)
	return nil
}

func (f *fakeInter) OriginalResponse(context.Context) (*discordgo.Message, error) {
	return nil, errors.New("no original response")
}

func (f *fakeInter) DeleteOriginal(context.Context) error { return nil }

func (f *fakeInter) Followup(_ context.Context, params *discordgo.WebhookParams) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, &discordgo.InteractionResponseData{Embeds: params.Embeds, Flags: params.Flags})
	return &discordgo.Message{ID: "2"}, nil
}

func (f *fakeInter) Send(_ context.Context, msg bot.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.done = true
	f.sends = append(f.sends, msg)
	return nil
}

func (f *fakeInter) UserID() int64 { return f.userID }

func (f *fakeInter) Defer(_ context.Context, opts bot.DeferOptions) error {
	f.mu.Lock()
	f.done = true
	f.defers = append(f.defers, opts)
	onDefer := f.onDefer
	f.mu.Unlock()
	if onDefer != nil {
		onDefer()
	}
	return nil
}

func (f *fakeInter) EditOriginalMessage(_ context.Context, msg bot.Message) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits = append(f.edits, msg)
	return &discordgo.Message{ID: "3"}, nil
}

func (f *fakeInter) lastSend(t *testing.T) bot.Message {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sends) == 0 {
		t.Fatal("nothing was sent")
	}
	return f.sends[len(f.sends)-1]
}

func (f *fakeInter) deferCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.defers)
}

// errorTitle returns the title of the private error sent to the
// interaction, like the Python support.error_title.
func (f *fakeInter) errorTitle(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.messages) == 0 {
		t.Fatal("no error was sent")
	}
	message := f.messages[len(f.messages)-1]
	if message.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatal("the error is not private")
	}
	return message.Embeds[0].Title
}

// testCatalog is the catalog of the Python tests' support module.
func testCatalog(t *testing.T, items string) *catalog.Catalog {
	t.Helper()
	parsed, err := catalog.ValidateItems([]byte(items))
	if err != nil {
		t.Fatal(err)
	}
	_, logger := logtest.New()
	cat := catalog.New(httpx.New("http://127.0.0.1:1", logger), logger)
	if err := cat.Initialize(parsed); err != nil {
		t.Fatal(err)
	}
	return cat
}

const supportItems = `{"items": [
	{"id": "TEST_MEMENTO", "name": "Test Memento", "category": "MEMENTO", "material": "PAPER"},
	{"id": "TEST_HELMET", "name": "Test Helmet", "material": "LEATHER_HELMET", "category": "HELMET", "color": "1,2,3"}
]}`

// testCog is a cog on fakes, with separate log recorders for the two
// Python loggers.
type testCog struct {
	*Cog
	db        *fakeDB
	logs      *logtest.Recorder
	viewsLogs *logtest.Recorder
}

func newTestCog(t *testing.T, db *fakeDB, players Players, cat *catalog.Catalog) *testCog {
	t.Helper()
	if cat == nil {
		cat = testCatalog(t, supportItems)
	}
	if players == nil {
		players = fakePlayers{}
	}
	cog := New(Deps{Items: db, Players: players, Catalog: cat, IsOwner: func(int64) bool { return true }})
	logs, logger := logtest.New()
	viewsLogs, viewsLogger := logtest.New()
	cog.logger = logger
	cog.renderer.Logger = viewsLogger
	return &testCog{Cog: cog, db: db, logs: logs, viewsLogs: viewsLogs}
}

// doc builds a document from key and value pairs.
func doc(pairs ...any) types.Document {
	out := types.Document{}
	for i := 0; i < len(pairs); i += 2 {
		out[pairs[i].(string)] = pairs[i+1]
	}
	return out
}

// sub builds an ordered embedded document.
func sub(pairs ...any) bson.D {
	out := bson.D{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, bson.E{Key: pairs[i].(string), Value: pairs[i+1]})
	}
	return out
}
