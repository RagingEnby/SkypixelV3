// Package motd watches the Hypixel MOTD. It ports
// skypixel/trackers/motdtracker.py: the MOTD of mc.hypixel.net is read from
// a status ping, or from api.mcstatus.io when the ping fails, and a change is
// broadcast to the MOTD subscribers.
package motd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/minecraft"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	// Name is the Python cog class name.
	Name string = "MotdTrackerCog"
	// Interval is the wait between polls.
	Interval time.Duration = 240 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.motdtracker"
	// StateName is the tracker's row in the state table, and the key that
	// holds the MOTD lines in it.
	StateName string = "motd"
	// Host is the server whose MOTD is tracked.
	Host string = "mc.hypixel.net"
	// MCStatusAPIURL is the fallback status API.
	MCStatusAPIURL string = "https://api.mcstatus.io/v2/status/java/mc.hypixel.net"
	// PingCooldown is how long after a ping later changes are sent without
	// one. A change pings only when more time than this has passed.
	PingCooldown time.Duration = 10 * time.Minute
)

// StatusClient pings a Minecraft server. *minecraft.Client implements it.
type StatusClient interface {
	GetStatus(ctx context.Context, host string) (*minecraft.Status, error)
}

// Deps is what the tracker needs.
type Deps struct {
	DB            *store.DB
	Status        StatusClient
	HTTP          *httpx.Client
	Subscriptions *subscriptions.Subscriptions
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
}

// Tracker polls the MOTD.
type Tracker struct {
	state  *store.State[json.RawMessage]
	subs   *subscriptions.Subscriptions
	logger *slog.Logger
	// fetch returns the MOTD lines. Tests replace it, as the Python tests
	// patched get_motd.
	fetch func(ctx context.Context) ([]string, error)
	// now returns the current time. Tests replace it.
	now func() time.Time

	mu       sync.Mutex
	lastPing time.Time
}

// New loads the saved MOTD.
func New(ctx context.Context, deps Deps) (*Tracker, error) {
	root := deps.Logger
	if root == nil {
		root = slog.Default()
	}
	logger := logging.Named(root, LoggerName)
	state, err := store.NewState[json.RawMessage](ctx, deps.DB, StateName)
	if err != nil {
		return nil, err
	}
	t := &Tracker{state: state, subs: deps.Subscriptions, logger: logger, now: time.Now}
	t.fetch = func(ctx context.Context) ([]string, error) {
		return GetMOTD(ctx, deps.Status, deps.HTTP, MCStatusAPIURL, logger)
	}
	return t, nil
}

// Name returns the Python cog class name.
func (t *Tracker) Name() string { return Name }

// Interval returns the wait between polls.
func (t *Tracker) Interval() time.Duration { return Interval }

// Logger returns the tracker's module logger.
func (t *Tracker) Logger() *slog.Logger { return t.logger }

// Close releases nothing; the tracker holds no resources of its own.
func (t *Tracker) Close(context.Context) error { return nil }

// GetMOTD returns the MOTD lines of mc.hypixel.net with surrounding spaces
// removed. When the ping fails with a lookup error, it asks the status API
// at apiURL instead. When that fails too, it returns the ping's error.
func GetMOTD(ctx context.Context, client StatusClient, http *httpx.Client, apiURL string, logger *slog.Logger) ([]string, error) {
	logger.Debug("getting mc.hypixel.net motd")
	status, directErr := client.GetStatus(ctx, Host)
	if directErr == nil {
		return splitLines(status.Description()), nil
	}
	if !minecraft.IsLookupError(directErr) {
		return nil, directErr
	}
	lines, err := motdFromAPI(ctx, http, apiURL)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		logger.Warn("Hypixel MOTD fallback lookup via api.mcstatus.io failed.")
		lines = nil
	}
	if lines == nil {
		return nil, directErr
	}
	logger.Warn("Direct Hypixel MOTD lookup failed; using api.mcstatus.io fallback.")
	return lines, nil
}

// motdFromAPI returns the MOTD lines from the status API, or nil when the
// server is offline or the answer has no raw MOTD.
func motdFromAPI(ctx context.Context, http *httpx.Client, url string) ([]string, error) {
	data, err := httpx.GetJSON[json.RawMessage](ctx, http, url)
	if err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil || top == nil {
		return nil, nil
	}
	if string(top["online"]) != "true" {
		return nil, nil
	}
	var motd map[string]json.RawMessage
	if json.Unmarshal(top["motd"], &motd) != nil || motd == nil {
		return nil, nil
	}
	raw, ok := motd["raw"]
	if !ok || len(raw) == 0 || raw[0] != '"' {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) != nil || text == "" {
		return nil, nil
	}
	return splitLines(text), nil
}

// splitLines splits text on newlines and strips each line as Python's
// str.strip does.
func splitLines(text string) []string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimFunc(line, format.IsPySpace)
	}
	return lines
}

// saved returns the saved MOTD lines and whether a list of text is saved.
func (t *Tracker) saved() ([]string, bool) {
	raw, ok := t.state.Get(StateName)
	if !ok {
		return nil, false
	}
	var lines []string
	if json.Unmarshal(raw, &lines) != nil || lines == nil {
		return nil, false
	}
	return lines, true
}

// shouldPing reports whether more than PingCooldown has passed since the
// last ping.
func (t *Tracker) shouldPing() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastPing.IsZero() || t.now().Sub(t.lastPing) > PingCooldown
}

// Poll saves a changed MOTD and announces it when a MOTD was already saved.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	motd, err := t.fetch(ctx)
	if err != nil {
		return 0, err
	}
	before, ok := t.saved()
	if ok && slices.Equal(before, motd) {
		return 0, nil
	}
	shown := "None"
	if ok {
		shown = reprList(before)
	}
	t.logger.Info(fmt.Sprintf("MOTD changed from %s to %s.", shown, reprList(motd)))
	var alerts []store.Alert
	if len(before) > 0 {
		alerts = t.onMOTDUpdate(before, motd)
	}
	pinged := t.shouldPing()
	encoded, err := json.Marshal(motd)
	if err != nil {
		return 0, err
	}
	data := t.state.Data().Clone()
	data.Set(StateName, encoded)
	if err := t.state.Replace(ctx, data, alerts); err != nil {
		return 0, err
	}
	if len(alerts) > 0 && pinged {
		t.mu.Lock()
		t.lastPing = t.now()
		t.mu.Unlock()
	}
	return 0, nil
}

func (t *Tracker) onMOTDUpdate(before, after []string) []store.Alert {
	var channels subscriptions.Channels
	if t.subs != nil {
		channels = t.subs.Motd
	}
	return embeds.Broadcast(channels, MOTDEmbed(before, after), t.shouldPing())
}

// MOTDEmbed returns the "Hypixel MOTD update!" embed.
func MOTDEmbed(before, after []string) *discordgo.MessageEmbed {
	embed := embeds.AddFooter(&discordgo.MessageEmbed{
		Type:  discordgo.EmbedTypeRich,
		Title: "Hypixel MOTD update!",
		Color: constants.DefaultEmbedColor,
	})
	embed.Fields = []*discordgo.MessageEmbedField{
		{Name: "Before", Value: format.ANSIBlock(before)},
		{Name: "After", Value: format.ANSIBlock(after)},
	}
	return embed
}

// reprList prints lines as Python prints a list of strings.
func reprList(lines []string) string {
	quoted := make([]string, len(lines))
	for i, line := range lines {
		quoted[i] = format.PyReprString(line)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
