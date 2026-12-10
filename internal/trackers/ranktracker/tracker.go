package ranktracker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	// Interval is the time between two polls.
	Interval time.Duration = 240 * time.Second
	// ConfirmPolls is how many polls in a row must return the same shrunken
	// rank lists before the tracker believes them.
	ConfirmPolls int = 3
	// StateName and WatchListName are the tracker state rows.
	StateName     string = "ranks"
	WatchListName string = "rankwatchlist"
)

// Players looks up many players by UUID. *mojang.Client implements it.
type Players interface {
	Bulk(ctx context.Context, identifiers []string) (map[string]*mojang.Player, error)
}

// Deps is what the tracker needs.
type Deps struct {
	DB *store.DB
	// Ranks is shared with the auction and status trackers and the /ranks
	// command.
	Ranks *Ranks
	// Players names new players when the rank list endpoint answers 429.
	Players       Players
	Subscriptions *subscriptions.Subscriptions
	// Channels renames the rank stat channels. Nil skips the renames.
	Channels Channels
	// Logger is the bot's root logger. Nil means slog.Default().
	Logger *slog.Logger
}

// Tracker is the rank tracker. It implements the bot's poller interface.
type Tracker struct {
	data          *store.State[PlayerRank]
	watchList     *store.State[WatchEntry]
	ranks         *Ranks
	players       Players
	subscriptions *subscriptions.Subscriptions
	channels      Channels
	logger        *slog.Logger

	// Tests replace these, as the Python tests patched get_rankname and
	// get_player_ranks.
	rankname    func(ctx context.Context, identifier string) (string, error)
	playerRanks func(ctx context.Context) (*store.Map[PlayerRank], error)

	// pollMu runs one poll at a time and guards the fields below.
	pollMu          sync.Mutex
	shrunkenPolls   int
	shrunkenChanges map[rankChange]struct{}
	// hasShrunken is false where Python's shrunken_changes was None.
	hasShrunken bool
}

// New loads the saved ranks and watchlist. The saved players become players
// of interest until the first poll.
func New(ctx context.Context, deps Deps) (*Tracker, error) {
	if deps.DB == nil || deps.Ranks == nil || deps.Players == nil || deps.Subscriptions == nil {
		return nil, errors.New("the rank tracker needs a database, the rank helpers, a player client, and the subscriptions")
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	data, err := store.NewState[PlayerRank](ctx, deps.DB, StateName)
	if err != nil {
		return nil, fmt.Errorf("load the saved ranks: %w", err)
	}
	watchList, err := store.NewState[WatchEntry](ctx, deps.DB, WatchListName)
	if err != nil {
		return nil, fmt.Errorf("load the rank watchlist: %w", err)
	}
	t := &Tracker{
		data:          data,
		watchList:     watchList,
		ranks:         deps.Ranks,
		players:       deps.Players,
		subscriptions: deps.Subscriptions,
		channels:      deps.Channels,
		logger:        logging.Named(logger, LoggerName),
	}
	t.rankname = t.ranks.Rankname
	t.playerRanks = t.ranks.PlayerRanks
	if stored := data.Data(); stored.Len() > 0 {
		t.ranks.AddPOI(stored.Keys()...)
	} else {
		t.logger.Warn("The saved rank lists are empty.")
	}
	return t, nil
}

// Name is the Python cog's class name.
func (t *Tracker) Name() string { return "RankTrackerCog" }

// Interval is the time between two polls.
func (t *Tracker) Interval() time.Duration { return Interval }

// Logger is the module logger, which logs a failed poll.
func (t *Tracker) Logger() *slog.Logger { return t.logger }

// Ranks returns the shared rank helpers.
func (t *Tracker) Ranks() *Ranks { return t.ranks }

// WatchList returns the watchlist state. /ranks watch and unwatch change it
// with SetAndSave and RemoveAndSave, so their checks and the scan's checks
// run under the same save lock.
func (t *Tracker) WatchList() *store.State[WatchEntry] { return t.watchList }

// Data returns the saved ranks, keyed by UUID.
func (t *Tracker) Data() *store.State[PlayerRank] { return t.data }

// Close cancels the rank name lookups in flight.
func (t *Tracker) Close(ctx context.Context) error { return t.ranks.Close(ctx) }

// Poll checks the watchlist, then compares the rank lists with the saved
// ones and saves the alerts for every change.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	t.pollMu.Lock()
	defer t.pollMu.Unlock()
	if err := t.doWatchlist(ctx); err != nil {
		return 0, err
	}
	playerRanks, err := t.playerRanks(ctx)
	if err != nil {
		if !httpx.IsStatus(err, 429) {
			return 0, err
		}
		fallback, fallbackErr := t.rawPlayerRanks(ctx)
		if fallbackErr != nil {
			return 0, fallbackErr
		}
		if fallback == nil {
			return 0, err
		}
		playerRanks = fallback
	}
	saved := t.data.Data()
	if saved.Len() == 0 {
		if err := t.data.Replace(ctx, playerRanks, nil); err != nil {
			return 0, err
		}
		if err := t.updateStatChannels(ctx, playerRanks); err != nil {
			return 0, err
		}
		t.logger.Info("Saved the first rank lists without alerts.")
		return 0, nil
	}
	if shrunken := ShrunkenRanks(saved, playerRanks); len(shrunken) > 0 {
		changes := rankChanges(saved, playerRanks)
		if t.hasShrunken && maps.Equal(changes, t.shrunkenChanges) {
			t.shrunkenPolls++
		} else {
			t.shrunkenPolls = 1
		}
		t.shrunkenChanges = changes
		t.hasShrunken = true
		if t.shrunkenPolls < ConfirmPolls {
			// A partial API response would announce mass rank removals.
			// Refetch and require the same result before trusting it.
			t.logger.Error(fmt.Sprintf("Rank lists shrank by more than half for %s. Check %d of %d.",
				strings.Join(shrunken, ", "), t.shrunkenPolls, ConfirmPolls))
			t.ranks.Invalidate()
			// The fetch already replaced the players of interest with the
			// partial lists. Keep watching the saved players until the
			// result is confirmed.
			t.ranks.AddPOI(saved.Keys()...)
			return 0, nil
		}
	}
	t.shrunkenPolls = 0
	t.shrunkenChanges = nil
	t.hasShrunken = false
	var alerts []store.Alert
	for uuid, player := range playerRanks.All() {
		old, ok := saved.Get(uuid)
		if !ok {
			alerts = append(alerts, t.onRankAdd(uuid, player.Name, player.Rank)...)
			continue
		}
		if old.Rank != player.Rank {
			alerts = append(alerts, t.onRankChange(uuid, player.Name, old.Rank, player.Rank)...)
		}
		if old.Name != player.Name {
			alerts = append(alerts, t.onNameChange(uuid, old.Name, player.Name, player.Rank)...)
		}
	}
	for uuid, player := range saved.All() {
		if !playerRanks.Has(uuid) {
			alerts = append(alerts, t.onRankRemove(uuid, player.Name, player.Rank)...)
		}
	}
	// Most polls find no change. Skip the write for those.
	if !sameRanks(playerRanks, saved) {
		if err := t.data.Replace(ctx, playerRanks, alerts); err != nil {
			return 0, err
		}
	}
	if err := t.updateStatChannels(ctx, playerRanks); err != nil {
		return 0, err
	}
	return 0, nil
}

// rawPlayerRanks builds the player ranks from the raw UUID lists when the
// rank list endpoint answers 429. Saved players keep their saved names; new
// players are named through the player API, and those it cannot name wait
// for a later poll. It returns nil when nothing is saved, so the caller
// returns the 429.
func (t *Tracker) rawPlayerRanks(ctx context.Context) (*store.Map[PlayerRank], error) {
	existing := t.data.Data()
	if existing.Len() == 0 {
		return nil, nil
	}
	raw, err := t.ranks.RawRankLists(ctx)
	if err != nil {
		return nil, err
	}
	var newUUIDs []string
	for _, uuids := range raw.All() {
		for _, uuid := range uuids {
			if !existing.Has(uuid) {
				newUUIDs = append(newUUIDs, uuid)
			}
		}
	}
	names := map[string]string{}
	if len(newUUIDs) > 0 {
		players, err := t.players.Bulk(ctx, newUUIDs)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			t.logger.Warn(fmt.Sprintf("Cannot resolve %d new ranked players during the raw rank fallback.", len(newUUIDs)),
				"error", err)
		default:
			for uuid, player := range players {
				names[uuid] = player.Name
			}
		}
	}
	playerRanks := store.NewMap[PlayerRank](existing.Len())
	skipped := 0
	for rank, uuids := range raw.All() {
		for _, uuid := range uuids {
			name := ""
			if old, ok := existing.Get(uuid); ok {
				name = old.Name
			} else if found, ok := names[uuid]; ok {
				name = found
			} else {
				skipped++
				continue
			}
			playerRanks.Set(uuid, PlayerRank{Rank: rank, Name: name})
		}
	}
	deferred := ""
	if skipped > 0 {
		deferred = fmt.Sprintf(" (%d new player lookups deferred)", skipped)
	}
	t.logger.Warn(fmt.Sprintf("The rank list API returned 429. Used raw rank UUIDs; name changes are paused until it recovers%s.", deferred))
	return playerRanks, nil
}

// doWatchlist looks up each watched player's rank name. The first scan
// records it; a later change drops the player from the watchlist and makes
// the next rank list read fetch again. A 429 stops the scan, because the
// next lookups would fail too.
func (t *Tracker) doWatchlist(ctx context.Context) error {
	for uuid, entry := range t.watchList.Data().All() {
		rankname, err := t.rankname(ctx, uuid)
		if err != nil {
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case httpx.IsStatus(err, 429):
				t.logger.Warn("The rank API rate limit stopped the watchlist scan.")
				return nil
			case mojang.IsNotFound(err):
				// The rank API has no record of this player yet. This is
				// not an error, so it should not log one on every poll.
				t.logger.Warn(fmt.Sprintf("The rank API does not know watched player %s.", uuid))
			default:
				t.logger.Error(fmt.Sprintf("Cannot update player %s in the rank watchlist.", uuid), "error", err)
			}
			continue
		}
		t.logger.Info(fmt.Sprintf("rank watchlist: %s -> %s", entry.rankText(), rankname))
		// /ranks unwatch or watch may have changed the entry during the
		// lookup. Write only if it is still the entry read above.
		if entry.RankName == nil {
			if _, err := t.watchList.SetAndSave(ctx, uuid, entry.WithRankName(rankname),
				store.SetOptions[WatchEntry]{Expected: store.Holding(entry)}); err != nil {
				return err
			}
			continue
		}
		if rankname != *entry.RankName {
			t.ranks.Invalidate()
			if _, err := t.watchList.RemoveAndSave(ctx, uuid, store.Holding(entry)); err != nil {
				return err
			}
		}
	}
	return nil
}
