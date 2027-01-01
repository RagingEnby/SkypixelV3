// Package zone announces new SkyBlock zones. It ports
// skypixel/trackers/zonetracker.py: the RagingEnby API lists the zones in
// SkyBlock's API, and zones not seen before are broadcast to the zone
// subscribers.
package zone

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	// Name is the Python cog class name.
	Name string = "ZoneTrackerCog"
	// Interval is the wait between polls.
	Interval time.Duration = 12000 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.zonetracker"
	// StateName is the tracker's row in the state table.
	StateName string = "zones"
	// Path is the zone list on the RagingEnby API.
	Path string = "/hypixel/skyblock/zones"
)

// ResponseError is an API answer without a zone list. Its message is the
// Python ValueError text.
type ResponseError struct{ Message string }

func (e *ResponseError) Error() string { return e.Message }

var errNoZones = &ResponseError{Message: "The zone API did not return a zones list."}

// Deps is what the tracker needs.
type Deps struct {
	DB            *store.DB
	HTTP          *httpx.Client
	Subscriptions *subscriptions.Subscriptions
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
}

// Tracker polls the zone list.
type Tracker struct {
	state  *store.State[json.RawMessage]
	subs   *subscriptions.Subscriptions
	logger *slog.Logger
	// fetch returns the current zones. Tests replace it, as the Python tests
	// patched get_zones.
	fetch func(ctx context.Context) ([]string, error)
}

// New loads the saved zones. An empty or missing list is set to [] in
// memory, as the Python cog's __init__ does.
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
	t.fetch = func(ctx context.Context) ([]string, error) {
		return GetZones(ctx, deps.HTTP, deps.HTTP.APIURL()+Path)
	}
	if len(t.saved()) == 0 {
		logger.Warn("The saved zone list is empty.")
		state.SetLocal(StateName, json.RawMessage("[]"))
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

// GetZones reads the zone list at url. Repeated zones are kept once, in
// their first position.
func GetZones(ctx context.Context, client *httpx.Client, url string) ([]string, error) {
	data, err := httpx.GetJSON[json.RawMessage](ctx, client, url)
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return nil, errNoZones
	}
	// Pointers tell JSON null apart from text. Python accepted only str
	// entries.
	var zones []*string
	if err := json.Unmarshal(object["zones"], &zones); err != nil || zones == nil {
		return nil, errNoZones
	}
	seen := make(map[string]bool, len(zones))
	unique := make([]string, 0, len(zones))
	for _, zone := range zones {
		if zone == nil {
			return nil, errNoZones
		}
		if !seen[*zone] {
			seen[*zone] = true
			unique = append(unique, *zone)
		}
	}
	return unique, nil
}

// saved returns the saved zone list. A value that is not a list of text
// reads as empty.
func (t *Tracker) saved() []string {
	raw, ok := t.state.Get(StateName)
	if !ok {
		return nil
	}
	var zones []string
	if err := json.Unmarshal(raw, &zones); err != nil {
		return nil
	}
	return zones
}

// Poll saves zones not seen before and announces them when zones were
// already saved.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	zones, err := t.fetch(ctx)
	if err != nil {
		return 0, err
	}
	saved := t.saved()
	known := make(map[string]bool, len(saved))
	for _, zone := range saved {
		known[zone] = true
	}
	var added []string
	for _, zone := range zones {
		if !known[zone] {
			known[zone] = true
			added = append(added, zone)
		}
	}
	if len(added) == 0 {
		return 0, nil
	}
	slices.Sort(added)
	var alerts []store.Alert
	if len(saved) > 0 {
		alerts = t.onNewZone(added)
	}
	encoded, err := json.Marshal(append(slices.Clip(saved), added...))
	if err != nil {
		return 0, err
	}
	data := t.state.Data().Clone()
	data.Set(StateName, encoded)
	return 0, t.state.Replace(ctx, data, alerts)
}

func (t *Tracker) onNewZone(zones []string) []store.Alert {
	t.logger.Debug(fmt.Sprintf("new zones detected: %s", pySet(zones)))
	var channels subscriptions.Channels
	if t.subs != nil {
		channels = t.subs.Zone
	}
	return embeds.Broadcast(channels, ZoneEmbed(zones), true)
}

// ZoneEmbed returns the "New SkyBlock Zone Added!" embed for the zones in
// the order given.
func ZoneEmbed(zones []string) *discordgo.MessageEmbed {
	return embeds.AddFooter(&discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Title:       "New SkyBlock Zone Added!",
		Description: fmt.Sprintf("New areas/zones have been added to SkyBlock's API.\n```\n%s\n```", strings.Join(zones, "\n")),
		Color:       constants.DefaultEmbedColor,
	})
}

// pySet prints the zones the way Python prints a set of strings.
func pySet(zones []string) string {
	quoted := make([]string, len(zones))
	for i, zone := range zones {
		quoted[i] = format.PyReprString(zone)
	}
	return "{" + strings.Join(quoted, ", ") + "}"
}
