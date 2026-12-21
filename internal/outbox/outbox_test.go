package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/delivery/deliverytest"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

// row is channel_id, thread_id, attempts, sent, and dead for one outbox row.
type row struct {
	channel, thread int64
	attempts        int
	sent, dead      bool
}

// harness is the Go version of NotificationTests' fake bot: a cached text
// channel 1, a fetch that finds nothing, and a database in a temp directory
// that is also the storage directory.
type harness struct {
	t       *testing.T
	dir     string
	path    string
	discord *deliverytest.Discord
	logs    *logtest.Recorder
	logger  *slog.Logger
	db      *store.DB
	outbox  *Outbox
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	logs, logger := logtest.New()
	h := &harness{
		t:       t,
		dir:     dir,
		path:    filepath.Join(dir, "skypixel.db"),
		discord: deliverytest.NewDiscord(deliverytest.TextChannel(1, "")),
		logs:    logs,
		logger:  logger,
	}
	h.restart()
	t.Cleanup(func() { _ = h.db.Close() })
	return h
}

// restart opens the database again, as the bot does when it starts.
func (h *harness) restart() {
	h.t.Helper()
	if h.db != nil {
		if err := h.db.Close(); err != nil {
			h.t.Fatal(err)
		}
	}
	db, err := store.Open(context.Background(), h.path, h.dir, h.logger)
	if err != nil {
		h.t.Fatal(err)
	}
	h.db = db
	h.outbox = New(db, delivery.New(h.discord, h.dir, h.logger), h.logger)
}

func (h *harness) rows() []row {
	h.t.Helper()
	conn, err := sql.Open("sqlite", h.path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer conn.Close()
	result, err := conn.Query("SELECT channel_id, thread_id, attempts, sent_at IS NOT NULL, dead FROM outbox ORDER BY id")
	if err != nil {
		h.t.Fatal(err)
	}
	defer result.Close()
	var rows []row
	for result.Next() {
		var r row
		var thread sql.NullInt64
		if err := result.Scan(&r.channel, &thread, &r.attempts, &r.sent, &r.dead); err != nil {
			h.t.Fatal(err)
		}
		r.thread = thread.Int64
		rows = append(rows, r)
	}
	if err := result.Err(); err != nil {
		h.t.Fatal(err)
	}
	return rows
}

func (h *harness) unsent() int {
	count := 0
	for _, r := range h.rows() {
		if !r.sent && !r.dead {
			count++
		}
	}
	return count
}

func (h *harness) save(alerts ...store.Alert) {
	h.t.Helper()
	if err := h.db.Commit(context.Background(), "test", map[string]string{}, alerts); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) flush(dueOnly bool) error {
	return h.outbox.Flush(context.Background(), dueOnly)
}

func (h *harness) mustFlush(dueOnly bool) {
	h.t.Helper()
	if err := h.flush(dueOnly); err != nil {
		h.t.Fatal(err)
	}
}

func text(s string) *string { return &s }

// versionTracker stands in for VersionTrackerCog, which wave 2 ports. It
// saves the new version and one alert per change in one transaction.
type versionTracker struct {
	state    *store.State[string]
	channels subscriptions.Channels
	versions []string
}

func (h *harness) versionTracker(version string) *versionTracker {
	h.t.Helper()
	state, err := store.NewState[string](context.Background(), h.db, "version")
	if err != nil {
		h.t.Fatal(err)
	}
	data := store.NewMap[string](1)
	data.Set("version", version)
	state.ResetLocal(data)
	return &versionTracker{state: state, channels: subscriptions.Channels{{ID: 1, Ping: "ping"}}}
}

func (v *versionTracker) poll(ctx context.Context) error {
	version := v.versions[0]
	v.versions = v.versions[1:]
	old, _ := v.state.Get("version")
	if old == version {
		return nil
	}
	data := store.NewMap[string](1)
	data.Set("version", version)
	embed := &discordgo.MessageEmbed{Description: fmt.Sprintf("`%s` ➡ `%s`", old, version)}
	return v.state.Replace(ctx, data, embeds.Broadcast(v.channels, embed, true))
}

func TestAlertSavedWithStateSurvivesARestartAndIsSent(t *testing.T) {
	h := newHarness(t)
	tracker := h.versionTracker("old")
	tracker.versions = []string{"new"}
	if err := tracker.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.discord.Attempts()) != 0 {
		t.Fatal("the poll sent a message")
	}
	h.restart()
	state, err := store.NewState[string](context.Background(), h.db, "version")
	if err != nil {
		t.Fatal(err)
	}
	if version, _ := state.Get("version"); version != "new" {
		t.Fatalf("version %q", version)
	}
	h.mustFlush(true)
	sent := h.discord.Sent()
	if len(sent) != 1 || sent[0].Message.Content != "ping" || sent[0].Message.Embeds[0].Description != "`old` ➡ `new`" {
		t.Fatalf("sent %+v", sent)
	}
	if h.unsent() != 0 {
		t.Fatal("alert left unsent")
	}
}

func TestStateSaveFailureDoesNotSendAlerts(t *testing.T) {
	h := newHarness(t)
	tracker := h.versionTracker("old")
	tracker.versions = []string{"new"}
	disk := errors.New("disk")
	h.db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointSave {
			return disk
		}
		return nil
	})
	if err := tracker.poll(context.Background()); !errors.Is(err, disk) {
		t.Fatalf("poll error %v", err)
	}
	h.db.SetWriteHook(nil)
	if version, _ := tracker.state.Get("version"); version != "old" {
		t.Fatalf("version %q", version)
	}
	h.mustFlush(true)
	if len(h.discord.Attempts()) != 0 || len(h.rows()) != 0 {
		t.Fatalf("attempts %d rows %v", len(h.discord.Attempts()), h.rows())
	}
}

func TestEachSavedChangeSendsItsOwnAlert(t *testing.T) {
	h := newHarness(t)
	tracker := h.versionTracker("old")
	tracker.versions = []string{"new", "new", "old", "new"}
	for range 4 {
		if err := tracker.poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		h.mustFlush(true)
	}
	if got := len(h.discord.Sent()); got != 3 {
		t.Fatalf("%d sends", got)
	}
	if version, _ := tracker.state.Get("version"); version != "new" {
		t.Fatalf("version %q", version)
	}
}

func TestFailedAlertRetriesWithItsThreadAfterARestart(t *testing.T) {
	h := newHarness(t)
	h.discord.Uncache(1)
	h.save(embeds.MakeAlert(1, text("ping"), 2, &discordgo.MessageEmbed{Title: "Alert"}))
	h.mustFlush(true)
	if got := h.logs.Messages(slog.LevelWarn); !reflect.DeepEqual(got, []string{"Cannot find the parent channel 1."}) {
		t.Fatalf("warnings %q", got)
	}
	if got := h.rows(); !reflect.DeepEqual(got, []row{{1, 2, 1, false, false}}) {
		t.Fatalf("rows %+v", got)
	}
	h.restart()
	h.discord.Cache(deliverytest.TextChannel(1, ""))
	h.discord.Cache(deliverytest.Thread(2, 1, ""))
	h.mustFlush(false)
	sent := h.discord.Sent()
	if len(sent) != 1 || sent[0].ChannelID != 2 || sent[0].Message.Content != "ping" || sent[0].Message.Embeds[0].Title != "Alert" {
		t.Fatalf("sent %+v", sent)
	}
	if h.unsent() != 0 {
		t.Fatal("alert left unsent")
	}
}

func TestArchivedThreadIsFetchedWhenNotCached(t *testing.T) {
	h := newHarness(t)
	h.discord.OnFetch(func(id int64) (*discordgo.Channel, error) { return deliverytest.Thread(id, 1, ""), nil })
	h.save(embeds.MakeAlert(1, text("ping"), 2, &discordgo.MessageEmbed{}))
	h.mustFlush(true)
	if got := h.discord.Fetched(); !reflect.DeepEqual(got, []int64{2}) {
		t.Fatalf("fetched %v", got)
	}
	if sent := h.discord.Sent(); len(sent) != 1 || sent[0].ChannelID != 2 {
		t.Fatalf("sent %+v", sent)
	}
	if h.unsent() != 0 {
		t.Fatal("alert left unsent")
	}
}

func TestArchivedAndLockedThreadIsReopenedDuringFlush(t *testing.T) {
	h := newHarness(t)
	h.discord.OnFetch(func(id int64) (*discordgo.Channel, error) {
		thread := deliverytest.Thread(id, 1, "")
		thread.ThreadMetadata = &discordgo.ThreadMetadata{Archived: true, Locked: true}
		return thread, nil
	})
	h.save(embeds.MakeAlert(1, text("ping"), 2, &discordgo.MessageEmbed{}))
	h.mustFlush(true)
	edits := h.discord.Edited()
	if len(edits) != 1 || edits[0].ChannelID != 2 || edits[0].Edit.Archived == nil || *edits[0].Edit.Archived || edits[0].Edit.Locked == nil || *edits[0].Edit.Locked {
		t.Fatalf("edits %+v", edits)
	}
	if sent := h.discord.Sent(); len(sent) != 1 || sent[0].ChannelID != 2 {
		t.Fatalf("sent %+v", sent)
	}
	if h.unsent() != 0 {
		t.Fatal("alert left unsent")
	}
}

func TestArchivedThreadSubscribedAsChannelIsFetched(t *testing.T) {
	h := newHarness(t)
	h.discord.OnFetch(func(id int64) (*discordgo.Channel, error) { return deliverytest.Thread(id, 9, ""), nil })
	h.save(embeds.MakeAlert(5, text("ping"), 0))
	h.mustFlush(true)
	if got := h.discord.Fetched(); !reflect.DeepEqual(got, []int64{5}) {
		t.Fatalf("fetched %v", got)
	}
	if sent := h.discord.Sent(); len(sent) != 1 || sent[0].ChannelID != 5 {
		t.Fatalf("sent %+v", sent)
	}
	if h.unsent() != 0 {
		t.Fatal("alert left unsent")
	}
}

func TestBroadcastRetriesOnlyTheFailedDestination(t *testing.T) {
	h := newHarness(t)
	h.discord.Cache(deliverytest.TextChannel(2, ""))
	var mu sync.Mutex
	failed := false
	h.discord.OnSend(func(channelID int64, _ *discordgo.MessageSend) (*discordgo.Message, error) {
		mu.Lock()
		defer mu.Unlock()
		if channelID == 2 && !failed {
			failed = true
			return nil, deliverytest.Unavailable()
		}
		return &discordgo.Message{}, nil
	})
	h.save(embeds.Broadcast(subscriptions.Channels{{ID: 1, Ping: "first"}, {ID: 2, Ping: "second"}}, &discordgo.MessageEmbed{}, true)...)
	h.mustFlush(true)
	if len(h.logs.Messages(slog.LevelError)) == 0 {
		t.Fatal("no error logged")
	}
	if h.unsent() != 1 {
		t.Fatalf("%d unsent", h.unsent())
	}
	h.mustFlush(false)
	counts := map[int64]int{}
	for _, attempt := range h.discord.Attempts() {
		counts[attempt.ChannelID]++
	}
	if !reflect.DeepEqual(counts, map[int64]int{1: 1, 2: 2}) {
		t.Fatalf("attempts %v", counts)
	}
	if h.unsent() != 0 {
		t.Fatal("alert left unsent")
	}
}

func TestFailedSendKeepsTheAlertAfterTrackerStateChanges(t *testing.T) {
	h := newHarness(t)
	tracker := h.versionTracker("old")
	tracker.versions = []string{"new", "new"}
	h.discord.OnSend(func(int64, *discordgo.MessageSend) (*discordgo.Message, error) {
		return nil, deliverytest.Unavailable()
	})
	ctx := context.Background()
	if err := tracker.poll(ctx); err != nil {
		t.Fatal(err)
	}
	h.mustFlush(true)
	if err := tracker.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.logs.Messages(slog.LevelError)) == 0 {
		t.Fatal("no error logged")
	}
	if version, _ := tracker.state.Get("version"); version != "new" {
		t.Fatalf("version %q", version)
	}
	if len(h.discord.Attempts()) != 1 || h.unsent() != 1 {
		t.Fatalf("attempts %d unsent %d", len(h.discord.Attempts()), h.unsent())
	}
	h.discord.OnSend(nil)
	h.mustFlush(false)
	if len(h.discord.Attempts()) != 2 || h.unsent() != 0 {
		t.Fatalf("attempts %d unsent %d", len(h.discord.Attempts()), h.unsent())
	}
}

// clockedDiscord records the clock at each cache lookup, as the Python test
// did with a get_channel side effect.
type clockedDiscord struct {
	*deliverytest.Discord
	clock *float64
	at    *[]float64
}

func (c clockedDiscord) Channel(id int64) *discordgo.Channel {
	*c.at = append(*c.at, *c.clock)
	return c.Discord.Channel(id)
}

func TestFailedSendIsRetriedWithBackoff(t *testing.T) {
	h := newHarness(t)
	h.discord.Uncache(1)
	h.save(embeds.MakeAlert(1, text("ping"), 0))
	var clock float64
	var attemptsAt []float64
	deliverer := delivery.New(clockedDiscord{h.discord, &clock, &attemptsAt}, h.dir, h.logger)
	outbox := New(h.db, deliverer, h.logger)
	outbox.Now = func() float64 { return clock }
	pending, err := h.db.DueAlerts(context.Background(), math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	// Created at a real time, so set the clock just after it.
	clock = pending[0].CreatedAt
	start := clock
	for range 10 * 60 * 4 {
		if err := outbox.Flush(context.Background(), true); err != nil {
			t.Fatal(err)
		}
		clock += 15
		if clock-start > 3*60*60 {
			break
		}
	}
	var gaps []float64
	for i := 1; i < len(attemptsAt); i++ {
		gaps = append(gaps, attemptsAt[i]-attemptsAt[i-1])
	}
	if len(gaps) < 8 || !reflect.DeepEqual(gaps[:7], []float64{15, 30, 60, 120, 240, 480, 900}) {
		t.Fatalf("gaps %v", gaps)
	}
	for _, gap := range gaps[7:] {
		if gap != 900 {
			t.Fatalf("gaps %v", gaps)
		}
	}
}

func TestAlertThatKeepsFailingIsDeadAfterSixHours(t *testing.T) {
	h := newHarness(t)
	h.discord.Uncache(1)
	h.save(embeds.MakeAlert(1, text("ping"), 0))
	pending, err := h.db.DueAlerts(context.Background(), math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	created := pending[0].CreatedAt
	if h.outbox.MaxAge != 6*60*60 {
		t.Fatalf("max age %v", h.outbox.MaxAge)
	}
	h.outbox.Now = func() float64 { return created + 6*60*60 - 1 }
	h.mustFlush(false)
	if got := h.rows(); !reflect.DeepEqual(got, []row{{1, 0, 1, false, false}}) {
		t.Fatalf("rows %+v", got)
	}
	h.outbox.Now = func() float64 { return created + 6*60*60 + 1 }
	h.mustFlush(false)
	if got := h.logs.Messages(slog.LevelError); !reflect.DeepEqual(got, []string{"Dropped an alert for channel 1 or thread None after 2 failed sends."}) {
		t.Fatalf("errors %q", got)
	}
	if got := h.rows(); !reflect.DeepEqual(got, []row{{1, 0, 2, false, true}}) {
		t.Fatalf("rows %+v", got)
	}
	h.discord.Cache(deliverytest.TextChannel(1, ""))
	h.mustFlush(false)
	if len(h.discord.Attempts()) != 0 {
		t.Fatal("a dead alert was sent")
	}
}

func TestUnexpectedSendErrorBacksOffWithoutBlockingTheChannel(t *testing.T) {
	h := newHarness(t)
	h.save(embeds.MakeAlert(1, text("first"), 0), embeds.MakeAlert(1, text("second"), 0))
	h.discord.FailSends(errors.New("connection reset"))
	h.mustFlush(true)
	if got := h.logs.Messages(slog.LevelError); !reflect.DeepEqual(got, []string{"Cannot send an alert to channel 1 or thread None."}) {
		t.Fatalf("errors %q", got)
	}
	if got := h.rows(); !reflect.DeepEqual(got, []row{{1, 0, 1, false, false}, {1, 0, 0, true, false}}) {
		t.Fatalf("rows %+v", got)
	}
	h.mustFlush(true)
	if got := len(h.discord.Attempts()); got != 2 {
		t.Fatalf("%d attempts", got)
	}
}

func TestBadSavedEmbedBacksOffLikeAFailedSend(t *testing.T) {
	h := newHarness(t)
	h.save(embeds.MakeAlert(1, text("first"), 0))
	conn, err := sql.Open("sqlite", h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`UPDATE outbox SET payload = '{"content": "x", "embeds": ["bad"]}'`); err != nil {
		t.Fatal(err)
	}
	h.mustFlush(true)
	if got := h.rows(); !reflect.DeepEqual(got, []row{{1, 0, 1, false, false}}) {
		t.Fatalf("rows %+v", got)
	}
	if len(h.discord.Attempts()) != 0 || len(h.logs.Messages(slog.LevelError)) != 1 {
		t.Fatalf("attempts %d errors %q", len(h.discord.Attempts()), h.logs.Messages(slog.LevelError))
	}
}

func TestUnreadablePayloadIsDeadAndOtherAlertsStillSend(t *testing.T) {
	h := newHarness(t)
	h.save(embeds.MakeAlert(1, text("first"), 0), embeds.MakeAlert(1, text("second"), 0), embeds.MakeAlert(1, text("third"), 0))
	conn, err := sql.Open("sqlite", h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var badID int64
	if err := conn.QueryRow(`SELECT id FROM outbox ORDER BY id LIMIT 1 OFFSET 1`).Scan(&badID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE outbox SET payload = '{"content": ' WHERE id = ?`, badID); err != nil {
		t.Fatal(err)
	}
	h.mustFlush(true)
	if got := h.rows(); !reflect.DeepEqual(got, []row{{1, 0, 0, true, false}, {1, 0, 0, false, true}, {1, 0, 0, true, false}}) {
		t.Fatalf("rows %+v", got)
	}
	sent := h.discord.Sent()
	if len(sent) != 2 || sent[0].Message.Content != "first" || sent[1].Message.Content != "third" {
		t.Fatalf("sent %+v", sent)
	}
	logged := h.logs.Messages(slog.LevelError)
	if len(logged) != 1 || !strings.Contains(logged[0], fmt.Sprintf("alert %d", badID)) {
		t.Fatalf("errors %q", logged)
	}
	// The next pass neither reads the dead row nor logs it again.
	h.mustFlush(true)
	if len(h.discord.Sent()) != 2 || len(h.logs.Messages(slog.LevelError)) != 1 {
		t.Fatalf("sent %d errors %q", len(h.discord.Sent()), h.logs.Messages(slog.LevelError))
	}
}

func TestConcurrentFlushesDoNotSendAMessageTwice(t *testing.T) {
	h := newHarness(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.discord.OnSend(func(int64, *discordgo.MessageSend) (*discordgo.Message, error) {
		once.Do(func() { close(entered) })
		<-release
		return &discordgo.Message{}, nil
	})
	h.save(embeds.MakeAlert(1, text("ping"), 0))
	errs := make(chan error, 2)
	go func() { errs <- h.flush(true) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("the first flush did not send")
	}
	go func() { errs <- h.flush(false) }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := len(h.discord.Attempts()); got != 1 {
		t.Fatalf("%d sends", got)
	}
	if h.unsent() != 0 {
		t.Fatal("alert left unsent")
	}
}

func TestFailedSentMarkIsRetriedWithoutSendingAgain(t *testing.T) {
	h := newHarness(t)
	h.save(embeds.MakeAlert(1, text("ping"), 0))
	disk := errors.New("disk")
	h.db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointUpdate {
			return disk
		}
		return nil
	})
	if err := h.flush(true); !errors.Is(err, disk) {
		t.Fatalf("flush error %v", err)
	}
	h.db.SetWriteHook(nil)
	if len(h.discord.Attempts()) != 1 {
		t.Fatal("not sent")
	}
	h.mustFlush(false)
	if len(h.discord.Attempts()) != 1 || h.unsent() != 0 {
		t.Fatalf("attempts %d unsent %d", len(h.discord.Attempts()), h.unsent())
	}
}

func TestSavedAlertsWakeTheSender(t *testing.T) {
	h := newHarness(t)
	h.outbox.PollInterval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.outbox.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	time.Sleep(50 * time.Millisecond)
	sent := make(chan struct{})
	var once sync.Once
	h.discord.OnSend(func(int64, *discordgo.MessageSend) (*discordgo.Message, error) {
		once.Do(func() { close(sent) })
		return &discordgo.Message{}, nil
	})
	h.save(embeds.MakeAlert(1, text("x"), 0))
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Fatal("the saved alert did not wake the sender")
	}
}

func TestRunStopsWhenCancelled(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.outbox.Run(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestMutedFlagKeepsAlertsUntilUnmuted(t *testing.T) {
	h := newHarness(t)
	muteFile := filepath.Join(h.dir, delivery.MutedFile)
	if err := os.WriteFile(muteFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deliverer := delivery.New(h.discord, h.dir, h.logger)
	if message, err := deliverer.SendToChannel(context.Background(), 1, delivery.SendOptions{Content: "direct"}); message != nil || err != nil {
		t.Fatalf("got %v, %v", message, err)
	}
	if len(h.logs.Messages(slog.LevelWarn)) != 1 {
		t.Fatalf("warnings %q", h.logs.Messages(slog.LevelWarn))
	}
	h.save(embeds.MakeAlert(1, text("ping"), 0, &discordgo.MessageEmbed{Title: "Alert"}))
	h.mustFlush(false)
	if len(h.discord.Attempts()) != 0 || h.unsent() != 1 {
		t.Fatalf("attempts %d unsent %d", len(h.discord.Attempts()), h.unsent())
	}
	if err := os.Remove(muteFile); err != nil {
		t.Fatal(err)
	}
	h.mustFlush(true)
	if len(h.discord.Attempts()) != 1 || h.unsent() != 0 {
		t.Fatalf("attempts %d unsent %d", len(h.discord.Attempts()), h.unsent())
	}
}

func TestForbiddenInAnExternalServerDropsTheAlert(t *testing.T) {
	h := newHarness(t)
	h.discord.Cache(deliverytest.TextChannel(1, "1348544168263422012"))
	h.discord.FailSends(deliverytest.Forbidden())
	h.save(embeds.MakeAlert(1, text("ping"), 0, &discordgo.MessageEmbed{Title: "Alert"}))
	h.mustFlush(true)
	lines := h.logs.Lines(slog.LevelWarn)
	if len(lines) == 0 {
		t.Fatal("no warning")
	}
	for _, line := range lines {
		if line.Level != slog.LevelWarn {
			t.Fatalf("line %+v", line)
		}
	}
	if got := h.rows(); !reflect.DeepEqual(got, []row{{1, 0, 1, false, true}}) {
		t.Fatalf("rows %+v", got)
	}
	h.mustFlush(false)
	if len(h.discord.Attempts()) != 1 {
		t.Fatal("a dropped alert was sent again")
	}
}

func TestForbiddenInTheDevServerRetriesTheAlert(t *testing.T) {
	h := newHarness(t)
	h.discord.Cache(deliverytest.TextChannel(1, strconv.FormatInt(constants.DevServerID, 10)))
	h.discord.FailSends(deliverytest.Forbidden())
	h.save(embeds.MakeAlert(1, text("ping"), 0, &discordgo.MessageEmbed{Title: "Alert"}))
	h.mustFlush(true)
	if len(h.logs.Messages(slog.LevelError)) == 0 {
		t.Fatal("no error logged")
	}
	if h.unsent() != 1 {
		t.Fatalf("%d unsent", h.unsent())
	}
	h.mustFlush(false)
	if len(h.discord.Attempts()) != 2 || h.unsent() != 0 {
		t.Fatalf("attempts %d unsent %d", len(h.discord.Attempts()), h.unsent())
	}
}

func TestMuteDuringFlushPreservesExpiredAlerts(t *testing.T) {
	h := newHarness(t)
	h.save(store.Alert{ChannelID: 1, Content: text("first")}, store.Alert{ChannelID: 1, Content: text("second")})
	now := store.Now() + DefaultMaxAge + 1
	h.outbox.Now = func() float64 { return now }
	muteFile := filepath.Join(h.dir, delivery.MutedFile)
	h.discord.OnSend(func(int64, *discordgo.MessageSend) (*discordgo.Message, error) {
		if err := os.WriteFile(muteFile, nil, 0600); err != nil {
			return nil, err
		}
		return &discordgo.Message{}, nil
	})
	h.mustFlush(true)
	if rows := h.rows(); len(rows) != 2 || !rows[0].sent || rows[1].sent || rows[1].dead || rows[1].attempts != 0 {
		t.Fatalf("unexpected rows after muting: %+v", rows)
	}
	h.discord.OnSend(nil)
	if err := os.Remove(muteFile); err != nil {
		t.Fatal(err)
	}
	h.mustFlush(true)
	if rows := h.rows(); !rows[1].sent || len(h.discord.Sent()) != 2 {
		t.Fatalf("unexpected rows after unmuting: %+v", rows)
	}
}

func TestImageSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	alert := embeds.MakeAlert(1, nil, 0, &discordgo.MessageEmbed{Image: &discordgo.MessageEmbedImage{URL: "attachment://matches.png"}})
	alert.ImagePNG = []byte("image data")
	h.save(alert)
	h.restart()
	h.mustFlush(true)
	msg := h.discord.Sent()[0].Message
	if len(msg.Files) != 1 || msg.Embeds[0].Image.URL != "attachment://"+msg.Files[0].Name {
		t.Fatal("missing attachment")
	}
	data, err := io.ReadAll(msg.Files[0].Reader)
	if err != nil || string(data) != "image data" {
		t.Fatalf("attachment %q: %v", data, err)
	}
}
