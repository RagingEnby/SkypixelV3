package ranktracker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeAPI is the RagingEnby API. It counts requests by path.
type fakeAPI struct {
	mu       sync.Mutex
	hits     map[string]int
	handlers map[string]http.HandlerFunc
}

func newFakeAPI(t testing.TB) (*fakeAPI, *httptest.Server) {
	t.Helper()
	api := &fakeAPI{hits: map[string]int{}, handlers: map[string]http.HandlerFunc{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	return api, server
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

func (f *fakeAPI) handle(path string, handler http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[path] = handler
}

// json answers path with body.
func (f *fakeAPI) json(path, body string) {
	f.handle(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
}

func (f *fakeAPI) status(path string, code int) {
	f.handle(path, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
}

func (f *fakeAPI) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

// clock is a settable time source.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Unix(1_000_000, 0)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakePlayers is the player API's bulk lookup.
type fakePlayers struct {
	mu      sync.Mutex
	calls   [][]string
	players map[string]*mojang.Player
	err     error
}

func (f *fakePlayers) Bulk(_ context.Context, identifiers []string) (map[string]*mojang.Player, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slices.Clone(identifiers))
	if f.err != nil {
		return nil, f.err
	}
	return f.players, nil
}

// fakeChannels is the Discord channel cache and rename call.
type fakeChannels struct {
	mu       sync.Mutex
	channels map[int64]*discordgo.Channel
	renames  []rename
	lookups  int
	err      error
	// panics, when set, is the value each rename panics with.
	panics any
	// inFlight and maxInFlight measure rename concurrency. block, when set,
	// holds each rename until it is closed.
	inFlight, maxInFlight int
	block                 chan struct{}
}

func newFakeChannels(channels ...*discordgo.Channel) *fakeChannels {
	f := &fakeChannels{channels: map[int64]*discordgo.Channel{}}
	for _, channel := range channels {
		id, _ := strconv.ParseInt(channel.ID, 10, 64)
		f.channels[id] = channel
	}
	return f
}

func textChannel(id int64, name string) *discordgo.Channel {
	return &discordgo.Channel{ID: strconv.FormatInt(id, 10), Name: name, Type: discordgo.ChannelTypeGuildText}
}

func (f *fakeChannels) Channel(id int64) *discordgo.Channel {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	channel := f.channels[id]
	if channel == nil {
		return nil
	}
	copied := *channel
	return &copied
}

func (f *fakeChannels) RenameChannel(_ context.Context, id int64, name string) error {
	f.mu.Lock()
	if panics := f.panics; panics != nil {
		f.mu.Unlock()
		panic(panics)
	}
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	block := f.block
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
	f.renames = append(f.renames, rename{channelID: id, name: name})
	if f.err != nil {
		return f.err
	}
	if channel := f.channels[id]; channel != nil {
		channel.Name = name
	}
	return nil
}

func (f *fakeChannels) renamed() []rename {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.renames)
}

func (f *fakeChannels) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

// rankSubs builds rank subscriptions from key, id, ping triples in order.
func rankSubs(sections ...subscriptions.RankSection) *subscriptions.Subscriptions {
	return &subscriptions.Subscriptions{Rank: sections}
}

func section(key string, channels ...subscriptions.Channel) subscriptions.RankSection {
	return subscriptions.RankSection{Key: key, Channels: channels}
}

func channel(id int64, ping string) subscriptions.Channel {
	return subscriptions.Channel{ID: id, Ping: ping}
}

// defaultSubs follows youtube and staff with one channel each, and every
// other rank in channel 9.
func defaultSubs() *subscriptions.Subscriptions {
	return rankSubs(
		section("youtube", channel(1, "yt")),
		section("staff", channel(2, "staff")),
		section("special", channel(9, "s")),
	)
}

type env struct {
	api      *fakeAPI
	server   *httptest.Server
	db       *store.DB
	ranks    *Ranks
	clock    *clock
	players  *fakePlayers
	channels *fakeChannels
	logs     *logtest.Recorder
	tracker  *Tracker
}

type envOptions struct {
	subs     *subscriptions.Subscriptions
	channels *fakeChannels
}

func newEnv(t testing.TB, opts envOptions) *env {
	t.Helper()
	api, server := newFakeAPI(t)
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "skypixel.db"), "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	logs, logger := logtest.New()
	ranks := NewRanks(httpx.New(server.URL, quiet), logger)
	clk := newClock()
	ranks.now = clk.Now
	subs := opts.subs
	if subs == nil {
		subs = defaultSubs()
	}
	channels := opts.channels
	if channels == nil {
		channels = newFakeChannels()
	}
	players := &fakePlayers{}
	tracker, err := New(context.Background(), Deps{
		DB: db, Ranks: ranks, Players: players, Subscriptions: subs, Channels: channels, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tracker.Close(context.Background()) })
	return &env{
		api: api, server: server, db: db, ranks: ranks, clock: clk, players: players,
		channels: channels, logs: logs, tracker: tracker,
	}
}

// ranksOf builds saved ranks from uuid, name, rank triples.
func ranksOf(entries ...[3]string) *store.Map[PlayerRank] {
	data := store.NewMap[PlayerRank](len(entries))
	for _, entry := range entries {
		data.Set(entry[0], PlayerRank{Name: entry[1], Rank: entry[2]})
	}
	return data
}

// sixYouTubers is Python's {str(i): {"name": f"P{i}", "rank": "youtube"}}.
func sixYouTubers() *store.Map[PlayerRank] {
	data := store.NewMap[PlayerRank](6)
	for i := range 6 {
		data.Set(strconv.Itoa(i), PlayerRank{Name: "P" + strconv.Itoa(i), Rank: "youtube"})
	}
	return data
}

func plain[V any](data *store.Map[V]) map[string]V {
	out := map[string]V{}
	for key, value := range data.All() {
		out[key] = value
	}
	return out
}

// queued returns the alerts waiting in the outbox, oldest first.
type queuedAlert struct {
	ChannelID int64
	Content   string
	Title     string
}

func queued(t testing.TB, db *store.DB) []queuedAlert {
	t.Helper()
	pending, err := db.DueAlerts(context.Background(), math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]queuedAlert, 0, len(pending))
	for _, alert := range pending {
		item := queuedAlert{ChannelID: alert.ChannelID}
		if alert.Content != nil {
			item.Content = *alert.Content
		}
		if len(alert.Embeds) > 0 {
			var embed discordgo.MessageEmbed
			if err := json.Unmarshal(alert.Embeds[0], &embed); err != nil {
				t.Fatal(err)
			}
			item.Title = embed.Title
		}
		out = append(out, item)
	}
	return out
}

// staticRanks returns a playerRanks replacement that answers each call with
// the next result, and repeats the last one.
func staticRanks(results ...*store.Map[PlayerRank]) func(context.Context) (*store.Map[PlayerRank], error) {
	var mu sync.Mutex
	index := 0
	return func(context.Context) (*store.Map[PlayerRank], error) {
		mu.Lock()
		defer mu.Unlock()
		result := results[min(index, len(results)-1)]
		index++
		return result.Clone(), nil
	}
}

func str(text string) *string { return &text }

// waitUntil waits up to two seconds for cond.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func jsonResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func id(n int64) *int64 { return &n }
