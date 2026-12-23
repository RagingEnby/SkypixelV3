// Package status rotates the bot's Discord custom status. It ports
// skypixel/trackers/status.py: each poll shows the next of the server count,
// the credit line, a special rank's player count, or a rare item's count.
package status

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
)

const (
	// Name is the Python cog class name.
	Name string = "StatusUpdaterCog"
	// Interval is the wait between polls.
	Interval time.Duration = 20 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.status"
	// CountTTL is how long an item count is reused. The counts change
	// slowly, so each item is counted twice an hour at most.
	CountTTL time.Duration = 30 * time.Minute
)

// RankStatuses are the ranks whose player counts the rotation shows.
var RankStatuses = [...]string{
	"staff",
	"youtube",
	"pig_plus_plus_plus",
	"innit",
	"events",
	"mojang",
	"mcp",
}

// ItemCountStatuses are the items whose counts the rotation shows.
var ItemCountStatuses = [...]string{
	"CAKE_SOUL",
	"DUECES_BUILDER_CLAY",
	"POTATO_BASKET",
	"ANCIENT_ELEVATOR",
	"WIZARD_PORTAL_MEMENTO",
	"RACING_HELMET",
	"DCTR_SPACE_HELM",
}

// statusCount is the length of one rotation.
const statusCount = 2 + len(RankStatuses) + len(ItemCountStatuses)

// ErrGatewayClosed means the Discord gateway closed while the status was
// being sent. Presence implementations wrap it, as Python caught
// ConnectionResetError and disnake.ConnectionClosed.
var ErrGatewayClosed = errors.New("the Discord gateway connection is closed")

// Presence is the part of the bot the status needs. The bot implements it
// with discordgo's UpdateStatusComplex.
type Presence interface {
	// GatewayOpen reports whether the gateway connection is open. It is
	// false between connections.
	GatewayOpen() bool
	// SetCustomStatus sets the bot online with a custom status of text.
	// It returns an error wrapping ErrGatewayClosed when the connection
	// closes during the update.
	SetCustomStatus(ctx context.Context, text string) error
	// GuildCount returns how many servers the bot is in.
	GuildCount() int
}

// Ranks is the part of the rank tracker the status needs.
type Ranks interface {
	// CachedRankCount returns the player count of a special rank from the
	// cached rank lists, or false when no lists are cached.
	CachedRankCount(rank string) (int64, bool)
	// RankCounts asks the API for the player count of each rank.
	RankCounts(ctx context.Context) (map[string]int64, error)
	// FormatRank returns the rank's tag, such as [YOUTUBE].
	FormatRank(rank string) string
}

// ItemCounter counts documents in the item database.
// *mongostore.ItemRepository implements it.
type ItemCounter interface {
	CountDocuments(ctx context.Context, filter any) (int64, error)
}

// Names looks up item names. *catalog.Catalog implements it.
type Names interface {
	Name(itemID string) (string, error)
}

// Deps is what the tracker needs.
type Deps struct {
	Presence Presence
	Ranks    Ranks
	Items    ItemCounter
	Names    Names
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
}

type cachedCount struct {
	at    time.Time
	count int64
}

// Tracker rotates the status.
type Tracker struct {
	presence Presence
	ranks    Ranks
	items    ItemCounter
	names    Names
	logger   *slog.Logger
	// now returns the current time. Tests replace it.
	now func() time.Time

	mu     sync.Mutex
	index  int
	counts map[string]cachedCount
}

// New returns the status tracker. It keeps no saved state.
func New(deps Deps) (*Tracker, error) {
	root := deps.Logger
	if root == nil {
		root = slog.Default()
	}
	return &Tracker{
		presence: deps.Presence,
		ranks:    deps.Ranks,
		items:    deps.Items,
		names:    deps.Names,
		logger:   logging.Named(root, LoggerName),
		now:      time.Now,
		counts:   map[string]cachedCount{},
	}, nil
}

// Name returns the Python cog class name.
func (t *Tracker) Name() string { return Name }

// Interval returns the wait between polls.
func (t *Tracker) Interval() time.Duration { return Interval }

// Logger returns the tracker's module logger.
func (t *Tracker) Logger() *slog.Logger { return t.logger }

// Close releases nothing; the tracker holds no resources of its own.
func (t *Tracker) Close(context.Context) error { return nil }

// Poll shows the next status. The rotation moves on even when this status
// fails, so one broken status cannot hold it.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	t.mu.Lock()
	index := t.index
	t.index = (t.index + 1) % statusCount
	t.mu.Unlock()
	return 0, t.changeStatus(ctx, index)
}

func (t *Tracker) changeStatus(ctx context.Context, index int) error {
	switch {
	case index == 0:
		return t.changePresence(ctx, fmt.Sprintf("In %d servers", t.presence.GuildCount()))
	case index == 1:
		return t.changePresence(ctx, "Made by @ragingenby")
	case index < 2+len(RankStatuses):
		return t.rankStatus(ctx, RankStatuses[index-2])
	default:
		return t.itemCountStatus(ctx, ItemCountStatuses[index-2-len(RankStatuses)])
	}
}

// changePresence sets the status, or skips it while the gateway reconnects.
func (t *Tracker) changePresence(ctx context.Context, text string) error {
	if !t.presence.GatewayOpen() {
		t.logger.Warn("Skipping status update while the Discord gateway is reconnecting.")
		return nil
	}
	t.logger.Debug(fmt.Sprintf("Changing status to '%s'", text))
	err := t.presence.SetCustomStatus(ctx, text)
	if errors.Is(err, ErrGatewayClosed) {
		t.logger.Warn(fmt.Sprintf("Skipping status update while the Discord gateway is reconnecting: %v", err))
		return nil
	}
	return err
}

func (t *Tracker) rankStatus(ctx context.Context, rank string) error {
	count, ok := t.ranks.CachedRankCount(rank)
	if !ok {
		counts, err := t.ranks.RankCounts(ctx)
		if err != nil {
			return err
		}
		// A rank with no players can be missing from the counts response.
		count = counts[rank]
		t.logger.Debug("Updated the rank status using the counts endpoint.")
	}
	return t.changePresence(ctx, fmt.Sprintf("Tracking %s %s players", format.Commaize(count), t.ranks.FormatRank(rank)))
}

func (t *Tracker) itemCount(ctx context.Context, itemID string) (int64, error) {
	t.mu.Lock()
	cached, ok := t.counts[itemID]
	t.mu.Unlock()
	if ok && t.now().Sub(cached.at) < CountTTL {
		return cached.count, nil
	}
	count, err := t.items.CountDocuments(ctx, bson.D{{Key: "itemId", Value: itemID}})
	if err != nil {
		return 0, err
	}
	t.mu.Lock()
	t.counts[itemID] = cachedCount{at: t.now(), count: count}
	t.mu.Unlock()
	return count, nil
}

func (t *Tracker) itemCountStatus(ctx context.Context, itemID string) error {
	name, err := t.names.Name(itemID)
	if err != nil {
		name = itemID
	}
	count, err := t.itemCount(ctx, itemID)
	if err != nil {
		return err
	}
	return t.changePresence(ctx, fmt.Sprintf("Tracking %s %s items", format.Commaize(count), name))
}
