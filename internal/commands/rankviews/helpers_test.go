package rankviews

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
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
	api   *fakeAPI
	ranks *ranktracker.Ranks
	cog   *Cog
}

func newEnv(t *testing.T) *env {
	t.Helper()
	api := &fakeAPI{hits: map[string]int{}, handlers: map[string]http.HandlerFunc{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	ranks := ranktracker.NewRanks(httpx.New(server.URL, quiet), quiet)
	t.Cleanup(func() { _ = ranks.Close(context.Background()) })
	return &env{api: api, ranks: ranks, cog: New(Deps{Ranks: ranks})}
}
