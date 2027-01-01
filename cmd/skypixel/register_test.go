package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/commands/owner"
	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/status"
)

// newRegisterBot builds a real bot on the real services, the repository's
// subscriptions, and the test catalog. Its session reaches discord.
func newRegisterBot(t *testing.T, discord *fakeDiscord) (*bot.Bot, *logtest.Recorder) {
	t.Helper()
	storage := liveEnv(t)
	settings := config.Load()
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
	subs, err := subscriptions.Load(subscriptionsPath(t))
	if err != nil {
		t.Fatal(err)
	}
	logs, logger := logtest.New()
	services := newServices(settings, logger)
	if err := loadTestItems(context.Background(), services, storage); err != nil {
		t.Fatal(err)
	}
	b, err := bot.New(context.Background(), bot.Options{
		Settings:      settings,
		Subscriptions: subs,
		Services:      services,
		Logger:        logger,
		Session:       discord.session(t),
	})
	if err != nil {
		services.Close(context.Background())
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })
	return b, logs
}

// Port of test_the_bot_registers_all_existing_cogs_and_commands in
// tests/test_app.py, plus the poll intervals from
// test_poll_intervals_match_the_existing_bot in tests/test_trackers.py.
func TestTheBotRegistersAllExistingCogsAndCommands(t *testing.T) {
	b, _ := newRegisterBot(t, newFakeDiscord(http.StatusOK, false))
	w, err := register(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	wantCogs := []string{
		"AlphaTrackerCog", "AuctionTrackerCog", "FireSaleTrackerCog", "GuildCog",
		"ItemDBCog", "LoggerCog", "MotdTrackerCog", "RankTrackerCog",
		"StatusUpdaterCog", "VersionTrackerCog", "ZoneTrackerCog", "JobTrackerCog",
	}
	if len(w.cogs) != 12 || !slices.Equal(w.cogs, wantCogs) {
		t.Fatalf("cogs %v", w.cogs)
	}
	names := map[string]bool{}
	for _, command := range b.Commands() {
		names[command.Definition.Name] = true
	}
	if want := map[string]bool{"itemdb": true, "ranks": true, "Execute": true}; !maps.Equal(names, want) {
		t.Fatalf("commands %v", slices.Sorted(maps.Keys(names)))
	}
	if b.Session.Identify.Intents&discordgo.IntentsGuildMembers == 0 {
		t.Fatal("the members intent is off")
	}
	// disnake's chunk_guilds_at_startup=False has no setting here:
	// discordgo asks for members only when RequestGuildMembers is called.

	// Every cog with a poll method polls, in load_cogs order. Python
	// started each one from its on_ready listener; AddPoller starts them on
	// ready. AuctionTrackerCog keeps its own 15 second base delay.
	wantPollers := []struct {
		name     string
		interval time.Duration
	}{
		{"AlphaTrackerCog", 240 * time.Second},
		{"AuctionTrackerCog", 15 * time.Second},
		{"FireSaleTrackerCog", 120 * time.Second},
		{"MotdTrackerCog", 240 * time.Second},
		{"RankTrackerCog", 240 * time.Second},
		{"StatusUpdaterCog", 20 * time.Second},
		{"VersionTrackerCog", 120 * time.Second},
		{"ZoneTrackerCog", 12000 * time.Second},
		{"JobTrackerCog", 1800 * time.Second},
	}
	if len(w.pollers) != len(wantPollers) {
		t.Fatalf("%d pollers", len(w.pollers))
	}
	for i, want := range wantPollers {
		poller := w.pollers[i]
		withInterval, ok := poller.(bot.IntervalPoller)
		if poller.Name() != want.name || !ok || withInterval.Interval() != want.interval {
			t.Errorf("poller %d is %s", i, poller.Name())
		}
		if withLogger, ok := poller.(bot.LoggingPoller); !ok || withLogger.Logger() == nil {
			t.Errorf("%s has no module logger", poller.Name())
		}
	}
}

// The trackers share one rank cache, as the Python modules shared
// ranktracker's globals: the rank tracker's saved players are the auction
// tracker's players of interest.
func TestTheTrackersShareOneRankCache(t *testing.T) {
	b, _ := newRegisterBot(t, newFakeDiscord(http.StatusOK, false))
	w, err := register(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	var rankTracker *ranktracker.Tracker
	for _, poller := range w.pollers {
		if tracker, ok := poller.(*ranktracker.Tracker); ok {
			rankTracker = tracker
		}
	}
	if rankTracker == nil || rankTracker.Ranks() != w.ranks {
		t.Fatal("the rank tracker has its own rank cache")
	}
	uuid := "0123456789abcdef0123456789abcdef"
	if (poi{w.ranks}).Contains(uuid) {
		t.Fatal("unknown player is of interest")
	}
	w.ranks.AddPOI(uuid)
	if !(poi{w.ranks}).Contains(uuid) {
		t.Fatal("the auction tracker does not see the rank tracker's players")
	}
}

// The Execute command runs the owner actions on the bot's own database,
// catalog, and servers.
func TestTheOwnerCommandRunsTheActions(t *testing.T) {
	b, _ := newRegisterBot(t, newFakeDiscord(http.StatusOK, false))
	w, err := register(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	actions, ok := w.owner.Runner().(*owner.Actions)
	if !ok {
		t.Fatalf("runner %T", w.owner.Runner())
	}
	want := []string{
		"alpha", "auctions", "dmnotices", "firesales", "jobs", "motd",
		"ranks", "version", "zones",
	}
	if names := actions.StateNames(); !slices.Equal(names, want) {
		t.Fatalf("state names %v", names)
	}
	document := `{"version": "1.0"}`
	if err := b.DB.Commit(context.Background(), "version", json.RawMessage(document), nil); err != nil {
		t.Fatal(err)
	}
	got, err := actions.Do(context.Background(), owner.Request{Action: owner.TrackerStateAction, Args: []string{"version"}})
	if err != nil || got != "```json\n"+document+"\n```" {
		t.Fatalf("tracker-state %q, %v", got, err)
	}
	got, err = actions.Do(context.Background(), owner.Request{Action: owner.ServersAction})
	if err != nil || got != "The bot is in 0 servers." {
		t.Fatalf("servers %q, %v", got, err)
	}
	deps := ownerActionDeps(b, time.Time{})
	if deps.Catalog != b.Services.Catalog || deps.State != b.DB || deps.StorageDir != b.Settings.StorageDir {
		t.Fatalf("deps %+v", deps)
	}
}

// A bot without a catalog or database leaves those dependencies unset, so
// the actions report them missing instead of calling a nil pointer.
func TestOwnerActionDepsSkipMissingServices(t *testing.T) {
	deps := ownerActionDeps(&bot.Bot{Services: &bot.Services{}}, time.Time{})
	if deps.Catalog != nil || deps.State != nil {
		t.Fatalf("deps %+v", deps)
	}
}

// executePayload is disnake's to_dict of the Execute message command,
// from internal/commands/owner/testdata/golden.json.
const executePayload string = `{"type":3,"name":"Execute","default_member_permissions":null,"default_permission":true,"nsfw":false,"integration_types":[0],"contexts":null,"dm_permission":true}`

// Port of test_discord_command_schema in tests/test_contract.py over the
// whole command set: the global commands are exactly the fixture, and the
// only guild command is Execute in the dev server.
func TestCommandSyncPayloadsMatchTheFixture(t *testing.T) {
	b, _ := newRegisterBot(t, newFakeDiscord(http.StatusOK, false))
	if _, err := register(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "tests", "fixtures", "commands.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture []json.RawMessage
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	var global, guild []*bot.Command
	for _, command := range b.Commands() {
		if len(command.GuildIDs) == 0 {
			global = append(global, command)
		} else {
			guild = append(guild, command)
		}
	}
	// tests/support.command_schema sorts by name.
	slices.SortFunc(global, func(a, b *bot.Command) int { return strings.Compare(a.Definition.Name, b.Definition.Name) })
	if len(global) != len(fixture) {
		t.Fatalf("%d global commands, %d in the fixture", len(global), len(fixture))
	}
	for i, command := range global {
		assertPayload(t, command, fixture[i])
	}
	if len(guild) != 1 || guild[0].Definition.Name != "Execute" ||
		!slices.Equal(guild[0].GuildIDs, []int64{constants.DevServerID}) {
		t.Fatalf("guild commands %+v", guild)
	}
	assertPayload(t, guild[0], json.RawMessage(executePayload))
}

func assertPayload(t *testing.T, command *bot.Command, want json.RawMessage) {
	t.Helper()
	got, err := bot.Payload(command.Definition)
	if err != nil {
		t.Fatal(err)
	}
	var have, expected any
	if err := json.Unmarshal(got, &have); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &expected); err != nil {
		t.Fatal(err)
	}
	// The Go bot removes /ranks watch, unwatch, and watchlist, and adds an
	// optional query parameter to /ranks list.
	if command.Definition.Name == "ranks" {
		var options []any
		for _, option := range expected.(map[string]any)["options"].([]any) {
			sub := option.(map[string]any)
			switch sub["name"] {
			case "watch", "unwatch", "watchlist":
				continue
			case "list":
				sub["options"] = append(sub["options"].([]any), map[string]any{
					"name":        "query",
					"description": "Page number or part of a username to filter by",
					"type":        float64(3),
				})
			}
			options = append(options, option)
		}
		expected.(map[string]any)["options"] = options
	}
	if !reflect.DeepEqual(have, expected) {
		t.Fatalf("%s payload differs\n got %s\nwant %s", command.Definition.Name, got, want)
	}
}

// A cog that fails to load stops startup, and the bot closes the trackers
// already added and the shared clients, so nothing is left open.
func TestAFailedCogClosesTheBotAndTheClients(t *testing.T) {
	storage := liveEnv(t)
	restoreDiscordgoLogger(t)
	// A rank entry that is a number fails the rank tracker, the eighth
	// cog, after seven others loaded.
	db, err := store.Open(context.Background(), filepath.Join(storage, bot.DatabaseFile), storage, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(context.Background(), ranktracker.StateName, map[string]int{"player": 5}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	discord := newFakeDiscord(http.StatusOK, false)
	s := newTestStartup()
	s.loadCatalog = loadTestItems
	s.newBot = func(ctx context.Context, opts bot.Options) (runner, error) {
		opts.Session = discord.session(t)
		return newBot(ctx, opts)
	}
	err = run(context.Background(), s.startup)
	if err == nil || !strings.Contains(err.Error(), "load the saved ranks") {
		t.Fatalf("error %v", err)
	}
	if !httpClosed(t, s.services) {
		t.Fatal("the clients are open")
	}
	if requests := discord.Requests(); len(requests) != 0 {
		t.Fatalf("Discord calls %v", requests)
	}
	if log := readLog(t, storage, "skypixel.log"); !strings.Contains(log, "The bot has shut down.") {
		t.Fatalf("log %s", log)
	}
}

// Port of the login half of app.run: with a rejected token the bot gets as
// far as the Discord login, fails with disnake's LoginFailure text, and
// closes every tracker, client, and goroutine it started. MongoDB is on a
// closed port; nothing connects to it before the login.
func TestARejectedTokenStopsStartupCleanly(t *testing.T) {
	storage := liveEnv(t)
	restoreDiscordgoLogger(t)
	discord := newFakeDiscord(http.StatusUnauthorized, false)
	s := newTestStartup()
	s.loadCatalog = loadTestItems
	var registered *bot.Bot
	s.newBot = func(ctx context.Context, opts bot.Options) (runner, error) {
		opts.Session = discord.session(t)
		r, err := newBot(ctx, opts)
		registered, _ = r.(*bot.Bot)
		return r, err
	}
	before := goroutines()
	err := run(context.Background(), s.startup)
	var loginErr *bot.LoginError
	if !errors.As(err, &loginErr) || err.Error() != "Improper token has been passed." {
		t.Fatalf("error %v", err)
	}
	checkNoLeaks(t, before)
	if registered == nil || !registered.IsClosed() || len(registered.Commands()) != 3 {
		t.Fatal("the registered bot did not close")
	}
	if !httpClosed(t, s.services) {
		t.Fatal("the clients are open")
	}
	if requests := discord.Requests(); !slices.Equal(requests, []string{"GET /users/@me"}) {
		t.Fatalf("Discord calls %v", requests)
	}
	if tokens := discord.Tokens(); !slices.Equal(tokens, []string{"Bot " + testToken}) {
		t.Fatalf("tokens %v", tokens)
	}
	log := readLog(t, storage, "skypixel.log")
	if !strings.Contains(log, "The bot has shut down.") || strings.Contains(log, "Logged in as") {
		t.Fatalf("log %s", log)
	}
	noPanic(t, log, readLog(t, storage, "disnake.log"))
}

// signalPoller records its poll and its close. At close it notes whether
// the clients and the Discord session were still open, which shows the
// shutdown order.
type signalPoller struct {
	polled   chan struct{}
	services *bot.Services
	discord  *fakeDiscord
	t        *testing.T

	closed         bool
	clientsAtClose bool
	sessionAtClose bool
}

func (p *signalPoller) Name() string { return "SignalTestCog" }

func (p *signalPoller) Poll(context.Context) (time.Duration, error) {
	select {
	case p.polled <- struct{}{}:
	default:
	}
	return time.Hour, nil
}

func (p *signalPoller) Close(context.Context) error {
	p.closed = true
	p.clientsAtClose = !httpClosed(p.t, p.services)
	p.sessionAtClose = len(p.discord.CloseCodes()) == 0
	return nil
}

// The Python run installed SIGINT and SIGTERM handlers that closed the bot:
// cogs first, then the alert task, the shared clients, and the Discord
// session last. It also logged in, checked the subscribed channels once on
// the first ready, and started the trackers then.
func TestASignalShutsTheBotDownInOrder(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(signal.String(), func(t *testing.T) {
			storage := liveEnv(t)
			discord := newFakeDiscord(http.StatusOK, true)
			discord.startGateway(t)
			s := newTestStartup()
			s.loadCatalog = loadTestItems
			poller := &signalPoller{polled: make(chan struct{}, 1), discord: discord, t: t}
			clientsAtSessionClose := make(chan bool, 1)
			s.newBot = func(ctx context.Context, opts bot.Options) (runner, error) {
				opts.Session = discord.session(t)
				b, err := bot.New(ctx, opts)
				if err != nil {
					return nil, err
				}
				poller.services = opts.Services
				discord.mu.Lock()
				discord.onClose = func() { clientsAtSessionClose <- !httpClosed(t, opts.Services) }
				discord.mu.Unlock()
				b.AddPoller(poller)
				// The real status tracker shows its first status over the
				// gateway through the presence adapter.
				tracker, err := status.New(status.Deps{Presence: presence{b}, Logger: opts.Logger})
				if err != nil {
					return nil, err
				}
				b.AddPoller(tracker)
				return b, nil
			}
			before := goroutines()
			done := make(chan error, 1)
			go func() { done <- serve(s.startup) }()
			select {
			case <-poller.polled:
			case err := <-done:
				t.Fatalf("serve ended early: %v", err)
			case <-time.After(20 * time.Second):
				t.Fatalf("the trackers did not start; requests %v", discord.Requests())
			}
			discord.waitEvent(t, "presence")
			if err := syscall.Kill(syscall.Getpid(), signal); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("serve: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the bot did not shut down")
			}
			checkNoLeaks(t, before)

			if !poller.closed || !poller.clientsAtClose || !poller.sessionAtClose {
				t.Fatalf("cog close saw clients open %v, session open %v", poller.clientsAtClose, poller.sessionAtClose)
			}
			select {
			case open := <-clientsAtSessionClose:
				if open {
					t.Fatal("the session closed before the clients")
				}
			default:
				t.Fatal("the session sent no close frame")
			}
			if codes := discord.CloseCodes(); !slices.Equal(codes, []int{websocket.CloseNormalClosure}) {
				t.Fatalf("close codes %v", codes)
			}
			if !httpClosed(t, s.services) {
				t.Fatal("the clients are open")
			}
			assertPresence(t, discord.Frames(), "In 0 servers")

			log := readLog(t, storage, "skypixel.log")
			loggedIn := strings.Index(log, "Logged in as Skypixel.")
			problem := strings.Index(log, "Alert subscription problem: ")
			shutDown := strings.Index(log, "The bot has shut down.")
			if loggedIn < 0 || problem < loggedIn || shutDown < problem {
				t.Fatalf("log %s", log)
			}
			// The channel check runs once, on the first ready only.
			first := strings.Count(log, "Alert subscription problem: ")
			if want := countProblems(t); first != want {
				t.Fatalf("%d subscription problems logged, want %d", first, want)
			}
			noPanic(t, log)
		})
	}
}

// countProblems returns how many subscription problems the repository's
// file has for a bot that sees no channels.
func countProblems(t *testing.T) int {
	t.Helper()
	subs, err := subscriptions.Load(subscriptionsPath(t))
	if err != nil {
		t.Fatal(err)
	}
	return len(subscriptions.ChannelProblems(subscriptions.StateCache{State: discordgo.NewState()}, subs))
}

// assertPresence checks that the bot sent disnake's custom status payload.
func assertPresence(t *testing.T, frames []gatewayFrame, text string) {
	t.Helper()
	for _, frame := range frames {
		if frame.Op != 3 {
			continue
		}
		var update struct {
			Status     string `json:"status"`
			Activities []struct {
				Name  string `json:"name"`
				Type  int    `json:"type"`
				State string `json:"state"`
			} `json:"activities"`
		}
		if err := json.Unmarshal(frame.Data, &update); err != nil {
			t.Fatal(err)
		}
		if update.Status != "online" || len(update.Activities) != 1 ||
			update.Activities[0].Name != "Custom Status" || update.Activities[0].Type != 4 ||
			update.Activities[0].State != text {
			t.Fatalf("presence %s", frame.Data)
		}
		return
	}
	t.Fatalf("no presence update in %d frames", len(frames))
}

// Python read storage/muted before each send, so creating or removing it
// mutes or unmutes a running bot. The bot built from the settings reads it
// from SKYPIXEL_STORAGE_DIR the same way, for alerts and direct sends.
func TestTheMutedFileInTheStorageFolderMutesDiscordOutput(t *testing.T) {
	discord := newFakeDiscord(http.StatusOK, false)
	b, logs := newRegisterBot(t, discord)
	muted := filepath.Join(b.Settings.StorageDir, delivery.MutedFile)
	if b.Delivery.Muted() {
		t.Fatal("muted without the file")
	}
	if err := os.WriteFile(muted, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !b.Delivery.Muted() {
		t.Fatal("the muted file is ignored")
	}
	message, err := b.Delivery.SendToChannel(context.Background(), 1, delivery.SendOptions{Content: "hi"})
	if message != nil || err != nil {
		t.Fatalf("sent %v, %v", message, err)
	}
	if requests := discord.Requests(); len(requests) != 0 {
		t.Fatalf("Discord calls %v", requests)
	}
	want := "Discord output is muted; suppressed message to channel 1 (thread None)."
	if !slices.Contains(logs.Messages(slog.LevelWarn), want) {
		t.Fatalf("logs %v", logs.Messages(slog.LevelWarn))
	}
	if err := os.Remove(muted); err != nil {
		t.Fatal(err)
	}
	if b.Delivery.Muted() {
		t.Fatal("still muted after the file is gone")
	}
}

func TestPresenceReportsTheGatewayAndTheServers(t *testing.T) {
	session, err := discordgo.New("Bot " + testToken)
	if err != nil {
		t.Fatal(err)
	}
	b := &bot.Bot{Session: session}
	p := presence{b}
	if p.GatewayOpen() {
		t.Fatal("open before connecting")
	}
	session.DataReady = true
	if !p.GatewayOpen() {
		t.Fatal("closed while ready")
	}
	for _, id := range []string{"1", "2"} {
		if err := session.State.GuildAdd(&discordgo.Guild{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if p.GuildCount() != 2 {
		t.Fatalf("%d servers", p.GuildCount())
	}
}

// With no gateway socket, SetCustomStatus wraps status.ErrGatewayClosed,
// so the status tracker logs the reconnect warning instead of a failure.
func TestPresenceWithoutAGatewayIsAClosedGateway(t *testing.T) {
	session, err := discordgo.New("Bot " + testToken)
	if err != nil {
		t.Fatal(err)
	}
	err = presence{&bot.Bot{Session: session}}.SetCustomStatus(context.Background(), "In 0 servers")
	if !errors.Is(err, status.ErrGatewayClosed) || !errors.Is(err, discordgo.ErrWSNotFound) {
		t.Fatalf("error %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = presence{&bot.Bot{Session: session}}.SetCustomStatus(ctx, "x")
	if !errors.Is(err, context.Canceled) || errors.Is(err, status.ErrGatewayClosed) {
		t.Fatalf("cancelled error %v", err)
	}
}

func TestGatewayClosedErrors(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{discordgo.ErrWSNotFound, true},
		{websocket.ErrCloseSent, true},
		{&websocket.CloseError{Code: websocket.CloseAbnormalClosure}, true},
		{fmt.Errorf("write: %w", net.ErrClosed), true},
		{&net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EPIPE)}, true},
		{&net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true},
		{io.ErrUnexpectedEOF, false},
		{context.Canceled, false},
		{errors.New("json: unsupported value"), false},
	}
	for _, test := range tests {
		if got := gatewayClosed(test.err); got != test.want {
			t.Errorf("gatewayClosed(%v) = %v", test.err, got)
		}
	}
}
