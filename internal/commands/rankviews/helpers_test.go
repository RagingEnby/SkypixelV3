package rankviews

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeAPI is the RagingEnby API. It counts requests by path.
type fakeAPI struct {
	mu       sync.Mutex
	hits     map[string]int
	handlers map[string]http.HandlerFunc
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits[r.URL.Path]++
	handler := f.handlers[r.URL.Path]
	f.mu.Unlock()
	if handler == nil {
		http.NotFound(w, r)
		return
	}
	handler(w, r)
}

// json answers path with body.
func (f *fakeAPI) json(path string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

func (f *fakeAPI) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

// fakePlayers is the player API. Names match without case, like Mojang's.
type fakePlayers struct {
	mu      sync.Mutex
	players map[string]*mojang.Player
	err     error
	// gate, when set, holds each Get until it is closed.
	gate chan struct{}
}

func (f *fakePlayers) add(players ...*mojang.Player) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, player := range players {
		f.players[strings.ToLower(player.Name)] = player
	}
}

func (f *fakePlayers) Get(_ context.Context, identifier string) (*mojang.Player, error) {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if player := f.players[strings.ToLower(identifier)]; player != nil {
		copied := *player
		return &copied, nil
	}
	return nil, &mojang.NotFoundError{Identifier: identifier}
}

func (f *fakePlayers) Bulk(context.Context, []string) (map[string]*mojang.Player, error) {
	return nil, errors.New("the rankviews tests do not look up players in bulk")
}

// message is one thing a handler sent, with its embeds and components
// rendered when it was sent. Pages change later, so they are copied here.
type message struct {
	// Kind is "error" for an initial response, "send" for Send, "update" for
	// UpdateMessage, and "reply" for Reply.
	Kind       string
	Ephemeral  bool
	Embeds     []map[string]any
	Components any
	View       *bot.View
}

// fakeInter is a command, component, or modal interaction. It has no
// initial response, as in the Python tests, so errors are initial
// responses and sends are new messages.
type fakeInter struct {
	t      *testing.T
	userID int64

	mu   sync.Mutex
	sent []message
}

func newInter(t *testing.T, userID int64) *fakeInter {
	return &fakeInter{t: t, userID: userID}
}

func (f *fakeInter) record(kind string, ephemeral bool, embeds []*discordgo.MessageEmbed, view *bot.View) error {
	out := message{Kind: kind, Ephemeral: ephemeral, View: view}
	for _, embed := range embeds {
		out.Embeds = append(out.Embeds, toJSON(f.t, embed).(map[string]any))
	}
	if view != nil {
		out.Components = toJSON(f.t, view.Components())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, out)
	return nil
}

func (f *fakeInter) messages() []message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// only returns the one message the handler sent.
func (f *fakeInter) only() message {
	f.t.Helper()
	sent := f.messages()
	if len(sent) != 1 {
		f.t.Fatalf("sent %d messages, want 1: %+v", len(sent), sent)
	}
	return sent[0]
}

// title returns the title of the one embed the handler sent.
func (f *fakeInter) title() string {
	f.t.Helper()
	got := f.only()
	if len(got.Embeds) != 1 {
		f.t.Fatalf("sent %d embeds, want 1", len(got.Embeds))
	}
	title, _ := got.Embeds[0]["title"].(string)
	return title
}

func (f *fakeInter) ResponseDone() bool { return false }

func (f *fakeInter) SendMessage(_ context.Context, data *discordgo.InteractionResponseData) error {
	return f.record("error", data.Flags&discordgo.MessageFlagsEphemeral != 0, data.Embeds, nil)
}

func (f *fakeInter) OriginalResponse(context.Context) (*discordgo.Message, error) {
	return nil, errors.New("fakeInter has no original response")
}

func (f *fakeInter) DeleteOriginal(context.Context) error { return nil }

func (f *fakeInter) Followup(_ context.Context, params *discordgo.WebhookParams) (*discordgo.Message, error) {
	return &discordgo.Message{}, f.record("followup", params.Flags&discordgo.MessageFlagsEphemeral != 0, params.Embeds, nil)
}

func (f *fakeInter) Send(_ context.Context, msg bot.Message) error {
	return f.record("send", msg.Ephemeral, msg.Embeds, msg.View)
}

func (f *fakeInter) UpdateMessage(_ context.Context, msg bot.Message) error {
	return f.record("update", msg.Ephemeral, msg.Embeds, msg.View)
}

func (f *fakeInter) Reply(_ context.Context, msg bot.Message) error {
	return f.record("reply", msg.Ephemeral, msg.Embeds, msg.View)
}

func (f *fakeInter) UserID() int64 { return f.userID }

// botInter is a command interaction from userID, for the view's owner.
func botInter(userID string) *bot.Interaction {
	return &bot.Interaction{Interaction: &discordgo.Interaction{User: &discordgo.User{ID: userID}}}
}

// toJSON returns value as decoded JSON, with each credit footer, which is
// random, checked and replaced by "<credit>".
func toJSON(t *testing.T, value any) any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if embed, ok := out.(map[string]any); ok {
		if footer, ok := embed["footer"].(map[string]any); ok {
			if text, _ := footer["text"].(string); slices.Contains(constants.CreditFooters[:], text) {
				footer["text"] = "<credit>"
			}
		}
	}
	return out
}

type env struct {
	api     *fakeAPI
	db      *store.DB
	ranks   *ranktracker.Ranks
	tracker *ranktracker.Tracker
	players *fakePlayers
	owner   bool
	cog     *Cog
}

func newEnv(t *testing.T) *env {
	t.Helper()
	api := &fakeAPI{hits: map[string]int{}, handlers: map[string]http.HandlerFunc{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "skypixel.db"), "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ranks := ranktracker.NewRanks(httpx.New(server.URL, quiet), quiet)
	players := &fakePlayers{players: map[string]*mojang.Player{}}
	tracker, err := ranktracker.New(context.Background(), ranktracker.Deps{
		DB:            db,
		Ranks:         ranks,
		Players:       players,
		Subscriptions: &subscriptions.Subscriptions{Rank: subscriptions.Ranks{{Key: "special"}}},
		Logger:        quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tracker.Close(context.Background()) })
	e := &env{api: api, db: db, ranks: ranks, tracker: tracker, players: players}
	e.cog = New(Deps{Tracker: tracker, Players: players, IsOwner: func(int64) bool { return e.owner }})
	return e
}

// watch replaces the watchlist with data, a JSON object of watch entries.
func (e *env) watch(t *testing.T, data string) {
	t.Helper()
	entries := store.NewMap[ranktracker.WatchEntry](0)
	if err := json.Unmarshal([]byte(data), entries); err != nil {
		t.Fatal(err)
	}
	if err := e.tracker.WatchList().Replace(context.Background(), entries, nil); err != nil {
		t.Fatal(err)
	}
}

// saved returns the watchlist as the database holds it.
func (e *env) saved(t *testing.T) any {
	t.Helper()
	data, ok, err := e.db.LoadState(context.Background(), ranktracker.WatchListName)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
