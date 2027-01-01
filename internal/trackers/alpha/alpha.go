// Package alpha watches the Hypixel alpha server. It ports
// skypixel/trackers/alphatracker.py: the server's version, protocol, player
// limit, and MOTD are read from a status ping, and a change is broadcast to
// the alpha subscribers.
package alpha

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/minecraft"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	// Name is the Python cog class name.
	Name string = "AlphaTrackerCog"
	// Interval is the wait between polls.
	Interval time.Duration = 240 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.alphatracker"
	// StateName is the tracker's row in the state table.
	StateName string = "alpha"
	// Host is the alpha server's address.
	Host string = "alpha.hypixel.net"
)

// The keys of the flattened status, in the order Python built them.
const (
	KeyVersion    string = "MC Version"
	KeyProtocol   string = "Version Protocol"
	KeyMaxPlayers string = "Max Players"
	KeyMOTD       string = "MOTD"
)

// StatusClient pings a Minecraft server. *minecraft.Client implements it.
type StatusClient interface {
	GetStatus(ctx context.Context, host string) (*minecraft.Status, error)
}

// FieldError is a status without a field that flatten_status reads, where
// Python raised KeyError or TypeError. Its message names the missing key as
// a KeyError does.
type FieldError struct{ Key string }

func (e *FieldError) Error() string { return format.PyReprString(e.Key) }

// Deps is what the tracker needs.
type Deps struct {
	DB            *store.DB
	Status        StatusClient
	Subscriptions *subscriptions.Subscriptions
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
}

// Tracker polls the alpha server's status.
type Tracker struct {
	state  *store.State[json.RawMessage]
	subs   *subscriptions.Subscriptions
	logger *slog.Logger
	// fetch returns the flattened status. Tests replace it.
	fetch func(ctx context.Context) (*store.Map[json.RawMessage], error)
}

// New loads the saved status.
func New(ctx context.Context, deps Deps) (*Tracker, error) {
	root := deps.Logger
	if root == nil {
		root = slog.Default()
	}
	state, err := store.NewState[json.RawMessage](ctx, deps.DB, StateName)
	if err != nil {
		return nil, err
	}
	t := &Tracker{state: state, subs: deps.Subscriptions, logger: logging.Named(root, LoggerName)}
	t.fetch = func(ctx context.Context) (*store.Map[json.RawMessage], error) {
		return GetAlphaData(ctx, deps.Status)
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

// GetAlphaData pings the alpha server and flattens its status.
func GetAlphaData(ctx context.Context, client StatusClient) (*store.Map[json.RawMessage], error) {
	status, err := client.GetStatus(ctx, Host)
	if err != nil {
		return nil, err
	}
	return FlattenStatus(status.Raw)
}

// FlattenStatus picks the tracked values out of a raw status, keeping each
// one as the server sent it.
func FlattenStatus(raw json.RawMessage) (*store.Map[json.RawMessage], error) {
	top, err := object(raw, "version")
	if err != nil {
		return nil, err
	}
	// Read the fields in Python's order, so a status without several of
	// them fails on the same key.
	version, err := lookupObject(top, "version")
	if err != nil {
		return nil, err
	}
	name, err := lookup(version, "name")
	if err != nil {
		return nil, err
	}
	protocol, err := lookup(version, "protocol")
	if err != nil {
		return nil, err
	}
	players, err := lookupObject(top, "players")
	if err != nil {
		return nil, err
	}
	limit, err := lookup(players, "max")
	if err != nil {
		return nil, err
	}
	description, err := lookup(top, "description")
	if err != nil {
		return nil, err
	}
	flat := store.NewMap[json.RawMessage](4)
	flat.Set(KeyVersion, name)
	flat.Set(KeyProtocol, protocol)
	flat.Set(KeyMaxPlayers, limit)
	flat.Set(KeyMOTD, description)
	return flat, nil
}

// object decodes a JSON object. A value that is not an object fails with
// key.
func object(raw json.RawMessage, key string) (map[string]json.RawMessage, error) {
	var value map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value == nil {
		return nil, &FieldError{Key: key}
	}
	return value, nil
}

func lookup(data map[string]json.RawMessage, key string) (json.RawMessage, error) {
	value, ok := data[key]
	if !ok {
		return nil, &FieldError{Key: key}
	}
	return value, nil
}

func lookupObject(data map[string]json.RawMessage, key string) (map[string]json.RawMessage, error) {
	value, err := lookup(data, key)
	if err != nil {
		return nil, err
	}
	return object(value, key)
}

// Poll saves a changed status and announces the change when a status was
// already saved.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	status, err := t.fetch(ctx)
	if err != nil {
		return 0, err
	}
	saved := t.state.Data()
	if equalMaps(status, saved) {
		return 0, nil
	}
	var alerts []store.Alert
	if saved.Len() > 0 {
		t.logger.Info(fmt.Sprintf("%s != %s", reprMap(status), reprMap(saved)))
		alerts = t.onStatusUpdate(saved, status)
	}
	return 0, t.state.Replace(ctx, status, alerts)
}

func (t *Tracker) onStatusUpdate(before, after *store.Map[json.RawMessage]) []store.Alert {
	embed := StatusEmbed(before, after)
	if embed == nil {
		return nil
	}
	var channels subscriptions.Channels
	if t.subs != nil {
		channels = t.subs.Alpha
	}
	return embeds.Broadcast(channels, embed, true)
}

// StatusEmbed returns the "Alpha Status Updated!" embed with one field for
// each changed value, or nil when nothing changed.
func StatusEmbed(before, after *store.Map[json.RawMessage]) *discordgo.MessageEmbed {
	var changed []string
	for key, value := range after.All() {
		old, _ := before.Get(key)
		if !equalJSON(value, old) {
			changed = append(changed, key)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	embed := embeds.AddFooter(&discordgo.MessageEmbed{
		Type:  discordgo.EmbedTypeRich,
		Title: "Alpha Status Updated!",
		Color: constants.DefaultEmbedColor,
	})
	for _, key := range changed {
		old, _ := before.Get(key)
		value, _ := after.Get(key)
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
			Name:  key,
			Value: fieldValue(old, value),
		})
	}
	return embed
}

func fieldValue(before, after json.RawMessage) string {
	oldText, oldIsText := jsonText(before)
	newText, newIsText := jsonText(after)
	if oldIsText && newIsText && strings.Contains(oldText+newText, "§") {
		return "Before:\n" + format.ANSIBlock(strings.Split(oldText, "\n")) +
			"\nAfter:\n" + format.ANSIBlock(strings.Split(newText, "\n"))
	}
	return "Before: `" + pyStr(before) + "`\nAfter: `" + pyStr(after) + "`"
}

// equalMaps reports whether two states hold the same keys with equal
// values, as Python's dict equality does.
func equalMaps(a, b *store.Map[json.RawMessage]) bool {
	if a.Len() != b.Len() {
		return false
	}
	for key, value := range a.All() {
		other, ok := b.Get(key)
		if !ok || !equalJSON(value, other) {
			return false
		}
	}
	return true
}

// reprMap prints a state as Python prints a dict.
func reprMap(data *store.Map[json.RawMessage]) string {
	var out strings.Builder
	out.WriteByte('{')
	first := true
	for key, value := range data.All() {
		if !first {
			out.WriteString(", ")
		}
		first = false
		out.WriteString(format.PyReprString(key))
		out.WriteString(": ")
		out.WriteString(pyRepr(value))
	}
	out.WriteByte('}')
	return out.String()
}
