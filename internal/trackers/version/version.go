// Package version announces SkyBlock updates. It ports
// skypixel/trackers/versiontracker.py: the skills API reports the SkyBlock
// version, and a change is broadcast to the version subscribers.
package version

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	// Name is the Python cog class name.
	Name string = "VersionTrackerCog"
	// Interval is the wait between polls.
	Interval time.Duration = 120 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.versiontracker"
	// StateName is the tracker's row in the state table.
	StateName string = "version"
	// URL is the skills API, which carries the SkyBlock version.
	URL string = "https://api.hypixel.net/v2/resources/skyblock/skills"
)

// ResponseError is an API answer without a version. Its message is the
// Python ValueError text.
type ResponseError struct{ Message string }

func (e *ResponseError) Error() string { return e.Message }

var errNoVersion = &ResponseError{Message: "The skills API did not return a version."}

// Deps is what the tracker needs.
type Deps struct {
	DB            *store.DB
	HTTP          *httpx.Client
	Subscriptions *subscriptions.Subscriptions
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
}

// Tracker polls the SkyBlock version.
type Tracker struct {
	state  *store.State[json.RawMessage]
	subs   *subscriptions.Subscriptions
	logger *slog.Logger
	// fetch returns the current version. Tests replace it, as the Python
	// tests patched get_version.
	fetch func(ctx context.Context) (string, error)
}

// New loads the saved version.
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
	t := &Tracker{state: state, subs: deps.Subscriptions, logger: logger}
	t.fetch = func(ctx context.Context) (string, error) { return GetVersion(ctx, deps.HTTP, URL, logger) }
	if saved, _ := t.saved(); saved == "" {
		logger.Warn("The saved SkyBlock version is empty.")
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

// GetVersion reads the SkyBlock version from the skills API at url.
func GetVersion(ctx context.Context, client *httpx.Client, url string, logger *slog.Logger) (string, error) {
	data, err := httpx.GetJSON[json.RawMessage](ctx, client, url)
	if err != nil {
		return "", err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return "", errNoVersion
	}
	var version string
	if err := json.Unmarshal(object["version"], &version); err != nil || version == "" {
		return "", errNoVersion
	}
	logger.Debug(fmt.Sprintf("got version: %s", version))
	return version, nil
}

// saved returns the saved version and whether one is saved as text.
func (t *Tracker) saved() (string, bool) {
	raw, ok := t.state.Get(StateName)
	if !ok {
		return "", false
	}
	var version string
	if err := json.Unmarshal(raw, &version); err != nil {
		return "", false
	}
	return version, true
}

// Poll saves a new version and announces it when an older one was saved.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	version, err := t.fetch(ctx)
	if err != nil {
		return 0, err
	}
	before, ok := t.saved()
	if ok && before == version {
		return 0, nil
	}
	shown := "None"
	if ok {
		shown = before
	}
	t.logger.Debug(fmt.Sprintf("version update: %s => %s", shown, version))
	var alerts []store.Alert
	if before != "" {
		alerts = t.onVersionChange(before, version)
	}
	encoded, err := json.Marshal(version)
	if err != nil {
		return 0, err
	}
	data := t.state.Data().Clone()
	data.Set(StateName, encoded)
	return 0, t.state.Replace(ctx, data, alerts)
}

func (t *Tracker) onVersionChange(before, after string) []store.Alert {
	return embeds.Broadcast(t.channels(), VersionEmbed(before, after), true)
}

func (t *Tracker) channels() subscriptions.Channels {
	if t.subs == nil {
		return nil
	}
	return t.subs.Version
}

// VersionEmbed returns the "SkyBlock has updated!" embed.
func VersionEmbed(before, after string) *discordgo.MessageEmbed {
	return embeds.AddFooter(&discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Title:       "SkyBlock has updated!",
		Description: fmt.Sprintf("`%s` ➡ `%s`", before, after),
		Color:       constants.DefaultEmbedColor,
	})
}
