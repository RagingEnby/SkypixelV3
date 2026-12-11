package bot

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

func TestTheBotUsesDefaultIntentsWithMembersAndThePatronCheck(t *testing.T) {
	tb := newTestBot(t)
	if tb.Session.Identify.Intents != 53575423 {
		t.Fatalf("intents %d", tb.Session.Identify.Intents)
	}
	if tb.Session.Identify.Intents&discordgo.IntentsGuildMembers == 0 {
		t.Fatal("no members intent")
	}
	if !tb.Session.SyncEvents {
		t.Fatal("events are not handled in order")
	}
	if len(tb.checks) != 1 {
		t.Fatalf("%d checks", len(tb.checks))
	}
}

func TestFailedClientCloseDoesNotSkipTheOthers(t *testing.T) {
	var closedHTTP atomic.Bool
	errs := closeAll(context.Background(), []func(context.Context) error{
		func(context.Context) error { return errors.New("player client") },
		func(context.Context) error { closedHTTP.Store(true); return nil },
		func(context.Context) error { panic("item repository") },
	})
	if len(errs) != 2 || !closedHTTP.Load() {
		t.Fatalf("errors %v, http closed %v", errs, closedHTTP.Load())
	}

	tb := newTestBot(t)
	tb.closeServices = func(context.Context) []error { return []error{errors.New("player client")} }
	tb.Close(context.Background())
	if !tb.IsClosed() || !hasMessage(tb.logs, slog.LevelError, "A client failed to close.") {
		t.Fatalf("closed %v, lines %+v", tb.IsClosed(), tb.logs.Lines(slog.LevelError))
	}
	if !hasMessage(tb.logs, slog.LevelInfo, "The bot has shut down.") {
		t.Fatal("no shutdown line")
	}
}

func TestServicesCloseOnceAndCloseTheHTTPClient(t *testing.T) {
	services := &Services{HTTP: httpx.New("http://127.0.0.1:1", slog.New(slog.DiscardHandler))}
	if errs := services.Close(context.Background()); len(errs) != 0 {
		t.Fatal(errs)
	}
	if errs := services.Close(context.Background()); errs != nil {
		t.Fatal(errs)
	}
	if err := (&Services{}).LoadCatalog(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestLoadCatalogReturnsTheCatalogError(t *testing.T) {
	// A closed client fails at once, without a network request.
	client := httpx.New("http://127.0.0.1:1", slog.New(slog.DiscardHandler))
	client.Close()
	services := &Services{Catalog: catalog.New(client, slog.New(slog.DiscardHandler))}
	if err := services.LoadCatalog(context.Background(), t.TempDir()); !errors.Is(err, httpx.ErrClosed) {
		t.Fatalf("error %v", err)
	}
}

func TestOneFailedCogCloseDoesNotSkipOtherResources(t *testing.T) {
	tb := newTestBot(t)
	var goodCloses, serviceCloses atomic.Int32
	tb.AddCloser("FailedCog", func(context.Context) error { return errors.New("close failed") })
	tb.AddCloser("GoodCog", func(context.Context) error { goodCloses.Add(1); return nil })
	tb.closeServices = func(context.Context) []error { serviceCloses.Add(1); return nil }
	tb.Close(context.Background())
	tb.Close(context.Background())
	if goodCloses.Load() != 1 || serviceCloses.Load() != 1 || !tb.IsClosed() {
		t.Fatalf("good %d services %d", goodCloses.Load(), serviceCloses.Load())
	}
	if !hasMessage(tb.logs, slog.LevelError, "A cog failed to close.") {
		t.Fatal("no cog close error")
	}
}

func TestNotificationRetriesKeepOneTaskAndStopOnClose(t *testing.T) {
	tb := newTestBot(t)
	tb.dispatchReady()
	tb.outboxMu.Lock()
	first := tb.outboxDone
	tb.outboxMu.Unlock()
	if first == nil {
		t.Fatal("the alert sender did not start")
	}
	tb.dispatchReady()
	tb.outboxMu.Lock()
	second := tb.outboxDone
	tb.outboxMu.Unlock()
	if first != second {
		t.Fatal("a second ready started another sender")
	}
	tb.Close(context.Background())
	select {
	case <-first:
	default:
		t.Fatal("the sender still runs after close")
	}
	tb.startOutbox()
	tb.outboxMu.Lock()
	after := tb.outboxDone
	tb.outboxMu.Unlock()
	if after != first {
		t.Fatal("a ready after close started the sender")
	}
}

func TestReadyLogsTheUserAndChecksSubscriptionsOnce(t *testing.T) {
	tb := newTestBot(t)
	tb.Subscriptions = &subscriptions.Subscriptions{Version: subscriptions.Channels{{ID: 42, Ping: ""}}}
	var readies atomic.Int32
	tb.OnReady(func(context.Context) error { readies.Add(1); return nil })
	ready := &discordgo.Ready{User: &discordgo.User{ID: "5", Username: "Skypixel", Discriminator: "0"}, Application: &discordgo.Application{ID: "5"}}
	tb.event(t, "READY", `{}`, ready)
	waitFor(t, "ready", func() bool { return readies.Load() == 1 })
	if !hasMessage(tb.logs, slog.LevelInfo, "Logged in as Skypixel.") {
		t.Fatalf("lines %+v", tb.logs.Lines(slog.LevelInfo))
	}
	problems := 0
	for _, line := range tb.logs.Lines(slog.LevelWarn) {
		if strings.HasPrefix(line.Message, "Alert subscription problem:") {
			problems++
		}
	}
	tb.event(t, "READY", `{}`, ready)
	waitFor(t, "second ready", func() bool { return readies.Load() == 2 })
	again := 0
	for _, line := range tb.logs.Lines(slog.LevelWarn) {
		if strings.HasPrefix(line.Message, "Alert subscription problem:") {
			again++
		}
	}
	if problems == 0 || again != problems {
		t.Fatalf("problems logged %d then %d", problems, again)
	}
	if tb.applicationID() != "5" {
		t.Fatalf("application id %q", tb.applicationID())
	}
}

func TestStartupServersDelayReadyAndAreNotJoins(t *testing.T) {
	tb := newTestBot(t)
	tb.readyDelay = 80 * time.Millisecond
	var joins, readies atomic.Int32
	tb.OnGuildJoin(func(context.Context, *discordgo.Guild) error { joins.Add(1); return nil })
	tb.OnReady(func(context.Context) error { readies.Add(1); return nil })
	tb.event(t, "READY", `{}`, &discordgo.Ready{User: &discordgo.User{ID: "5", Username: "b", Discriminator: "0"}})
	start := time.Now()
	for range 3 {
		time.Sleep(40 * time.Millisecond)
		tb.event(t, "GUILD_CREATE", `{"id":"7","unavailable":false}`, &discordgo.GuildCreate{Guild: &discordgo.Guild{ID: "7"}})
	}
	waitFor(t, "ready", func() bool { return readies.Load() == 1 })
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Fatalf("ready after %v", elapsed)
	}
	if joins.Load() != 0 {
		t.Fatal("a startup server counted as a join")
	}
}

func TestGuildJoinRemoveAndOutages(t *testing.T) {
	tb := newTestBot(t)
	var mu sync.Mutex
	var events []string
	record := func(kind string) GuildHook {
		return func(_ context.Context, guild *discordgo.Guild) error {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, kind+" "+guild.ID+" "+guild.Name)
			return nil
		}
	}
	tb.OnGuildJoin(record("join"))
	tb.OnGuildRemove(record("remove"))
	// Not waiting for ready: these are live events.
	tb.event(t, "GUILD_CREATE", `{"id":"1","name":"New"}`, &discordgo.GuildCreate{Guild: &discordgo.Guild{ID: "1", Name: "New"}})
	tb.event(t, "GUILD_CREATE", `{"id":"2","unavailable":false}`, &discordgo.GuildCreate{Guild: &discordgo.Guild{ID: "2"}})
	tb.event(t, "GUILD_CREATE", `{"id":"3","unavailable":true}`, &discordgo.GuildCreate{Guild: &discordgo.Guild{ID: "3"}})
	tb.event(t, "GUILD_DELETE", `{"id":"4","unavailable":true}`, &discordgo.GuildDelete{Guild: &discordgo.Guild{ID: "4"}, BeforeDelete: &discordgo.Guild{ID: "4"}})
	tb.event(t, "GUILD_DELETE", `{"id":"5"}`, &discordgo.GuildDelete{Guild: &discordgo.Guild{ID: "5"}, BeforeDelete: &discordgo.Guild{ID: "5", Name: "Old"}})
	tb.event(t, "GUILD_DELETE", `{"id":"6"}`, &discordgo.GuildDelete{Guild: &discordgo.Guild{ID: "6"}})
	waitFor(t, "events", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 2
	})
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || !contains(events, "join 1 New") || !contains(events, "remove 5 Old") {
		t.Fatalf("events %q", events)
	}
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func TestMemberAndMessageHooks(t *testing.T) {
	tb := newTestBot(t)
	if err := tb.Session.State.GuildAdd(&discordgo.Guild{ID: "9"}); err != nil {
		t.Fatal(err)
	}
	var joins, leaves, messages atomic.Int32
	tb.OnMemberJoin(func(context.Context, *discordgo.Member) error { joins.Add(1); return nil })
	tb.OnRawMemberRemove(func(context.Context, *discordgo.GuildMemberRemove) error { leaves.Add(1); return nil })
	tb.OnMessage(func(context.Context, *discordgo.Message) error { messages.Add(1); return errors.New("hook failed") })
	tb.event(t, "GUILD_MEMBER_ADD", `{}`, &discordgo.GuildMemberAdd{Member: &discordgo.Member{GuildID: "9", User: &discordgo.User{ID: "1"}}})
	tb.event(t, "GUILD_MEMBER_ADD", `{}`, &discordgo.GuildMemberAdd{Member: &discordgo.Member{GuildID: "8", User: &discordgo.User{ID: "1"}}})
	tb.event(t, "GUILD_MEMBER_REMOVE", `{}`, &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: "8", User: &discordgo.User{ID: "1"}}})
	tb.event(t, "MESSAGE_CREATE", `{}`, &discordgo.MessageCreate{Message: &discordgo.Message{ID: "3"}})
	waitFor(t, "hooks", func() bool {
		return joins.Load() == 1 && leaves.Load() == 1 && messages.Load() == 1 &&
			hasMessage(tb.logs, slog.LevelError, "The on_message event failed.")
	})
	time.Sleep(20 * time.Millisecond)
	if joins.Load() != 1 {
		t.Fatal("a member of an uncached server was dispatched")
	}
}

// fakePoller records polls and returns scripted delays.
type fakePoller struct {
	mu       sync.Mutex
	polls    int
	results  []pollResult
	interval time.Duration
	polled   chan struct{}
	closed   atomic.Bool
	closeErr error
}

type pollResult struct {
	delay time.Duration
	err   error
	panic bool
}

func (p *fakePoller) Name() string { return "FakeTrackerCog" }

func (p *fakePoller) Interval() time.Duration { return p.interval }

func (p *fakePoller) Poll(ctx context.Context) (time.Duration, error) {
	p.mu.Lock()
	p.polls++
	var result pollResult
	if len(p.results) > 0 {
		result = p.results[0]
		p.results = p.results[1:]
	}
	p.mu.Unlock()
	defer func() { p.polled <- struct{}{} }()
	if result.panic {
		panic("poll exploded")
	}
	return result.delay, result.err
}

func (p *fakePoller) Close(context.Context) error {
	if p.closed.Swap(true) {
		panic("closed twice")
	}
	return p.closeErr
}

func waitPoll(t *testing.T, p *fakePoller, within time.Duration) {
	t.Helper()
	select {
	case <-p.polled:
	case <-time.After(within):
		t.Fatal("no poll")
	}
}

func TestPollerStartsOnceAndRetriesAfterErrors(t *testing.T) {
	tb := newTestBot(t)
	poller := &fakePoller{
		interval: 150 * time.Millisecond,
		polled:   make(chan struct{}, 10),
		results:  []pollResult{{err: errors.New("api down")}, {panic: true}, {delay: time.Millisecond}, {}},
	}
	tb.AddPoller(poller)
	tb.dispatchReady()
	tb.dispatchReady()
	waitPoll(t, poller, time.Second)
	start := time.Now()
	// A failed poll waits the interval.
	waitPoll(t, poller, time.Second)
	if gap := time.Since(start); gap < 120*time.Millisecond {
		t.Fatalf("retried after %v", gap)
	}
	waitPoll(t, poller, time.Second)
	// A one millisecond delay becomes one second.
	start = time.Now()
	select {
	case <-poller.polled:
		t.Fatalf("polled again after %v", time.Since(start))
	case <-time.After(500 * time.Millisecond):
	}
	failures := 0
	for _, line := range tb.logs.Lines(slog.LevelError) {
		if line.Message == "The FakeTrackerCog poll failed." {
			failures++
		}
	}
	if failures != 2 {
		t.Fatalf("%d failures logged", failures)
	}
	tb.Close(context.Background())
	if !poller.closed.Load() {
		t.Fatal("resources not closed")
	}
	poller.mu.Lock()
	defer poller.mu.Unlock()
	if poller.polls != 3 {
		t.Fatalf("%d polls; a second ready started another loop", poller.polls)
	}
}

func TestPollerUsesTheIntervalWhenPollReturnsZero(t *testing.T) {
	tb := newTestBot(t)
	poller := &fakePoller{interval: 100 * time.Millisecond, polled: make(chan struct{}, 10)}
	tb.AddPoller(poller)
	tb.dispatchReady()
	waitPoll(t, poller, time.Second)
	start := time.Now()
	waitPoll(t, poller, time.Second)
	if gap := time.Since(start); gap < 80*time.Millisecond || gap > 900*time.Millisecond {
		t.Fatalf("gap %v", gap)
	}
	if runner := tb.pollers[0]; runner.interval() != 100*time.Millisecond {
		t.Fatal("interval")
	}
	if newPollerRunner(plainPoller{}, tb.Logger).interval() != DefaultInterval {
		t.Fatal("default interval")
	}
}

type plainPoller struct{}

func (plainPoller) Name() string                                { return "Plain" }
func (plainPoller) Poll(context.Context) (time.Duration, error) { return 0, nil }
func (plainPoller) Close(context.Context) error                 { return nil }

// slowPoller blocks in Poll until its context ends, and records whether
// Close ran while a poll was still running.
type slowPoller struct {
	polling   atomic.Bool
	started   chan struct{}
	overlap   atomic.Bool
	closeRuns atomic.Int32
}

func (p *slowPoller) Name() string { return "SlowTrackerCog" }

func (p *slowPoller) Poll(ctx context.Context) (time.Duration, error) {
	p.polling.Store(true)
	defer p.polling.Store(false)
	close(p.started)
	<-ctx.Done()
	time.Sleep(20 * time.Millisecond)
	return 0, ctx.Err()
}

func (p *slowPoller) Close(context.Context) error {
	p.closeRuns.Add(1)
	p.overlap.Store(p.polling.Load())
	return nil
}

func TestSetActivityUsesACustomStatus(t *testing.T) {
	tb := newTestBot(t)
	status := activityStatus("Made by @ragingenby")
	activity := status.Activities[0]
	if status.Status != "online" || status.AFK || status.IdleSince != nil ||
		activity.Type != discordgo.ActivityTypeCustom || activity.Name != "Custom Status" || activity.State != "Made by @ragingenby" {
		t.Fatalf("status %+v, activity %+v", status, activity)
	}
	// No gateway connection: the tracker sees the reconnecting error.
	if err := tb.SetActivity(context.Background(), "In 5 servers"); !errors.Is(err, discordgo.ErrWSNotFound) {
		t.Fatalf("error %v", err)
	}
}

func TestPollerClosesOnceAfterTheLoopStops(t *testing.T) {
	tb := newTestBot(t)
	poller := &slowPoller{started: make(chan struct{})}
	tb.AddPoller(poller)
	tb.dispatchReady()
	<-poller.started
	tb.Close(context.Background())
	tb.Close(context.Background())
	if poller.closeRuns.Load() != 1 || poller.overlap.Load() {
		t.Fatalf("close ran %d times, during a poll: %v", poller.closeRuns.Load(), poller.overlap.Load())
	}
}

func TestPollerCloseErrorIsLoggedAsACogFailure(t *testing.T) {
	tb := newTestBot(t)
	poller := &fakePoller{interval: time.Hour, polled: make(chan struct{}, 10), closeErr: errors.New("close")}
	tb.AddPoller(poller)
	tb.Close(context.Background())
	if !poller.closed.Load() || !hasMessage(tb.logs, slog.LevelError, "A cog failed to close.") {
		t.Fatal("close error not logged")
	}
	tb.pollers[0].start(context.Background())
	if tb.pollers[0].running() {
		t.Fatal("a closed poller started")
	}
}

// stuckPoller ignores ctx in Poll, like a driver call that does not honor
// it, and records whether Close ran while a poll was still running.
type stuckPoller struct {
	polling   atomic.Bool
	started   chan struct{}
	release   chan struct{}
	overlap   atomic.Bool
	closeRuns atomic.Int32
}

func (p *stuckPoller) Name() string { return "StuckTrackerCog" }

func (p *stuckPoller) Poll(context.Context) (time.Duration, error) {
	p.polling.Store(true)
	defer p.polling.Store(false)
	close(p.started)
	<-p.release
	return 0, nil
}

func (p *stuckPoller) Close(context.Context) error {
	p.closeRuns.Add(1)
	p.overlap.Store(p.polling.Load())
	return nil
}

// Python's PollingCog.close awaited the cancelled task before
// close_resources. A poll that outlives the shutdown deadline keeps its
// resources: close reports it and skips Close instead of closing them under
// the running poll.
func TestPollerCloseWaitsForAPollThatIgnoresCancel(t *testing.T) {
	poller := &stuckPoller{started: make(chan struct{}), release: make(chan struct{})}
	runner := newPollerRunner(poller, slog.Default())
	runner.start(context.Background())
	<-poller.started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := runner.close(ctx)
	close(poller.release)
	if poller.overlap.Load() || poller.closeRuns.Load() != 0 {
		t.Fatalf("Close ran %d times, during a poll: %v", poller.closeRuns.Load(), poller.overlap.Load())
	}
	if err == nil || err.Error() != "the StuckTrackerCog poll did not stop: context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v", err)
	}
	if runner.close(context.Background()) != nil || poller.closeRuns.Load() != 0 {
		t.Fatal("a second close did something")
	}
}

// The bot logs a poll that did not stop as a cog that failed to close.
func TestAStuckPollIsLoggedAsACogFailure(t *testing.T) {
	tb := newTestBot(t)
	poller := &stuckPoller{started: make(chan struct{}), release: make(chan struct{})}
	defer close(poller.release)
	tb.AddPoller(poller)
	tb.dispatchReady()
	<-poller.started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	tb.Close(ctx)
	if poller.closeRuns.Load() != 0 {
		t.Fatal("Close ran during the poll")
	}
	if !hasMessage(tb.logs, slog.LevelError, "A cog failed to close.") {
		t.Fatal("the stuck poll was not logged")
	}
}
