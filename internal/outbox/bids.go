package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

const (
	// DefaultKeepEnded is how many seconds an auction is followed after it
	// ends.
	DefaultKeepEnded float64 = 60 * 60
	// DefaultKeepBehind is how many seconds after its auction ends a message
	// that still shows an old bid is kept. An edit in an archived thread
	// fails until the next alert reopens the thread.
	DefaultKeepBehind float64 = 7 * 24 * 60 * 60
)

// MessageEditor edits the bot's own messages. *delivery.Deliverer implements
// it.
type MessageEditor interface {
	// Muted reports whether Discord output is muted.
	Muted() bool
	// EditEmbeds replaces a message's embeds. It returns
	// delivery.ErrMessageGone when the message was deleted.
	EditEmbeds(ctx context.Context, channelID, messageID int64, embeds []*discordgo.MessageEmbed) error
}

// Players looks up a player by UUID. *mojang.Client implements it.
type Players interface {
	Get(ctx context.Context, identifier string) (*mojang.Player, error)
}

// nameTimeout limits the lookup of a bidder's name, so a slow lookup does not
// hold back the edits of a channel for long.
const nameTimeout time.Duration = 10 * time.Second

// BidEditor edits posted auction alerts when their auction gets a higher
// bid. It runs beside the Outbox, so edits never hold back a new alert.
//
// The database holds the highest known bid and the bid each message shows,
// so several bids between two passes cost one edit, and a bid that comes in
// while Discord is down or muted is shown later.
type BidEditor struct {
	// RetryDelay is the first retry delay in seconds.
	RetryDelay float64
	// MaxRetryDelay caps the retry delay, in seconds.
	MaxRetryDelay float64
	// PollInterval is how long Run waits between passes when no bid is saved.
	PollInterval time.Duration
	// KeepEnded is how many seconds an auction is followed after it ends.
	KeepEnded float64
	// KeepBehind replaces KeepEnded for a message that shows an old bid.
	KeepBehind float64
	// Now returns the Unix time in seconds. Tests replace it.
	Now func() float64

	db      *store.DB
	editor  MessageEditor
	players Players
	logger  *slog.Logger
	// mu guards limited.
	mu sync.Mutex
	// limited holds the time until which Discord takes no edits.
	limited map[editLimit]float64
}

// editLimit names one of Discord's edit limits. Messages older than an hour
// have a stricter one, which must not hold back newer messages.
type editLimit struct {
	channel int64
	old     bool
}

// oldMessageAge is the age in seconds at which the stricter limit starts.
const oldMessageAge float64 = 60 * 60

func (e *BidEditor) limitOf(edit store.BidEdit) editLimit {
	// A message ID holds the creation time in milliseconds since 2015.
	const discordEpoch int64 = 1_420_070_400_000
	created := float64(edit.MessageID>>22+discordEpoch) / 1000
	return editLimit{channel: edit.ChannelID, old: e.Now()-created >= oldMessageAge}
}

// NewBidEditor returns a BidEditor with the outbox's timings.
func NewBidEditor(db *store.DB, editor MessageEditor, players Players, logger *slog.Logger) *BidEditor {
	if logger == nil {
		logger = slog.Default()
	}
	return &BidEditor{
		RetryDelay:    DefaultRetryDelay,
		MaxRetryDelay: DefaultMaxRetryDelay,
		PollInterval:  DefaultPollInterval,
		KeepEnded:     DefaultKeepEnded,
		KeepBehind:    DefaultKeepBehind,
		Now:           store.Now,
		db:            db,
		editor:        editor,
		players:       players,
		logger:        logging.Named(logger, LoggerName),
		limited:       map[editLimit]float64{},
	}
}

// isLimited reports whether Discord does not take the edit yet.
func (e *BidEditor) isLimited(edit store.BidEdit) bool {
	key := e.limitOf(edit)
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.limited[key] > e.Now()
}

func (e *BidEditor) limit(edit store.BidEdit, wait time.Duration) {
	key := e.limitOf(edit)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.limited[key] = e.Now() + max(wait, time.Second).Seconds()
}

// nextPass returns how long Run waits when no bid is saved: PollInterval, or
// less when a limit ends sooner. It drops the limits that have ended.
func (e *BidEditor) nextPass() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	wait, now := e.PollInterval, e.Now()
	for key, until := range e.limited {
		if until <= now {
			delete(e.limited, key)
			continue
		}
		// Round up, so the limit has ended when the pass runs.
		wait = min(wait, time.Duration((until-now)*float64(time.Second))+time.Millisecond)
	}
	return wait
}

// Flush edits the messages that show an old bid and are due, then forgets
// auctions that ended long ago. Channels are edited at the same time, since
// Discord limits edits per channel. It returns the database errors.
func (e *BidEditor) Flush(ctx context.Context) error {
	if e.editor.Muted() {
		// The next flush after unmute shows the newest bid.
		return nil
	}
	edits, err := e.db.DueBidEdits(ctx, e.Now())
	if err != nil {
		return err
	}
	channels := map[int64][]store.BidEdit{}
	for _, edit := range edits {
		channels[edit.ChannelID] = append(channels[edit.ChannelID], edit)
	}
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for _, edits := range channels {
		wg.Go(func() {
			for _, edit := range edits {
				if e.isLimited(edit) {
					continue
				}
				if err := e.apply(ctx, edit); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	now := e.Now()
	return e.db.PruneAuctions(ctx, int64((now-e.KeepEnded)*1000), int64((now-e.KeepBehind)*1000))
}

// apply edits one message and saves the result.
func (e *BidEditor) apply(ctx context.Context, edit store.BidEdit) error {
	text := embeds.CurrentBid(edit.Bid, e.bidderName(ctx, edit.Bidder), edit.BidAt)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	list, err := withBid(edit.Embeds, text)
	if err != nil {
		e.logger.Error(fmt.Sprintf("Cannot show new bids in message %d.", edit.MessageID), "error", err)
		return e.db.DeleteAuctionMessage(ctx, edit.MessageID)
	}
	err = safego.Call(func() error {
		return e.editor.EditEmbeds(ctx, edit.ChannelID, edit.MessageID, list)
	})
	var limited *discordgo.RateLimitError
	switch {
	case err == nil:
		return e.db.MarkBidShown(ctx, edit.MessageID, edit.Bid)
	case errors.As(err, &limited):
		// The edit stays due. The first pass after the wait shows the newest
		// bid, and edits under other limits go on.
		e.limit(edit, limited.RetryAfter)
		e.logger.Debug(fmt.Sprintf("Discord limits edits in channel %d for %s.", edit.ChannelID, limited.RetryAfter))
		return nil
	case errors.Is(err, delivery.ErrMessageGone):
		return e.db.DeleteAuctionMessage(ctx, edit.MessageID)
	case errors.Is(err, delivery.ErrMuted):
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	}
	// Later tries of the same edit usually fail for the same reason, such as
	// an archived thread, so only the first one is a warning.
	level := slog.LevelWarn
	if edit.Attempts > 0 {
		level = slog.LevelDebug
	}
	e.logger.Log(ctx, level, fmt.Sprintf("Cannot edit the bid in message %d of channel %d.", edit.MessageID, edit.ChannelID), "error", err)
	delay := math.Min(e.RetryDelay*math.Pow(2, float64(min(edit.Attempts, 10))), e.MaxRetryDelay)
	return e.db.MarkBidEditFailed(ctx, edit.MessageID, edit.Attempts+1, e.Now()+delay)
}

// bidderName returns the bidder's username, or their UUID when the lookup
// fails, because the bid matters more than the name. It is empty for an empty
// UUID.
func (e *BidEditor) bidderName(ctx context.Context, uuid string) string {
	if uuid == "" {
		return ""
	}
	lookupCtx, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	var name string
	err := safego.Call(func() error {
		player, err := e.players.Get(lookupCtx, uuid)
		if err == nil && player == nil {
			err = errors.New("the player lookup returned no player")
		}
		if err == nil {
			name = player.Name
		}
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			e.logger.Warn(fmt.Sprintf("Cannot find the name of bidder %s.", uuid), "error", err)
		}
		return uuid
	}
	return name
}

// withBid decodes a message's saved embeds and sets the Current Bid field,
// which is always in the first one.
func withBid(saved []byte, text string) ([]*discordgo.MessageEmbed, error) {
	var list []*discordgo.MessageEmbed
	if err := json.Unmarshal(saved, &list); err != nil {
		return nil, fmt.Errorf("decode the saved embeds: %w", err)
	}
	if len(list) > 0 && list[0] != nil {
		for _, field := range list[0].Fields {
			if field.Name == embeds.CurrentBidField {
				field.Value = text
				return list, nil
			}
		}
	}
	return nil, errors.New("the saved embeds have no Current Bid field")
}

// Run edits messages until ctx is cancelled. It wakes when a new bid is
// saved, and every PollInterval for retries.
func (e *BidEditor) Run(ctx context.Context) {
	saved := e.db.BidsSaved()
	for {
		if err := e.Flush(ctx); err != nil && ctx.Err() == nil {
			e.logger.Error("Cannot update the bids of auction alerts.", "error", err)
		}
		timer := time.NewTimer(e.nextPass())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-saved:
		case <-timer.C:
		}
		timer.Stop()
	}
}
