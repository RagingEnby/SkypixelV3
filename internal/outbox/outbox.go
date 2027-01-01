// Package outbox sends the alerts that trackers saved in the state database.
// It is the Go port of skypixel/storage/notifications.py.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// LoggerName is the Python logger name that outbox log lines keep.
const LoggerName string = "skypixel.storage.notifications"

// Default timings, in seconds, from the Python Outbox class.
const (
	DefaultMaxAttempts   int           = 30
	DefaultRetryDelay    float64       = 15
	DefaultMaxRetryDelay float64       = 15 * 60
	DefaultPollInterval  time.Duration = 15 * time.Second
	DefaultKeepFinished  float64       = 7 * 24 * 60 * 60
)

// Sender sends one message to a channel. *delivery.Deliverer implements it.
type Sender interface {
	// Muted reports whether Discord output is muted.
	Muted() bool
	// SendToChannel posts a message. A nil message with a nil error means
	// the send failed and was logged.
	SendToChannel(ctx context.Context, channelID int64, opts delivery.SendOptions) (*discordgo.Message, error)
}

// Outbox sends the alerts that trackers saved in the database with their
// state.
//
// A tracker poll saves its new state and its alerts in one transaction (see
// store.State.Replace). Run then sends each saved alert and marks it sent.
// Within one pass, alerts for one channel or thread go out in the order they
// were saved, and different channels are sent at the same time. An alert
// that is waiting to retry does not hold back later alerts for its channel,
// so a retried alert can arrive after newer ones.
//
// Delivery is at least once. If the bot stops after Discord accepts a
// message but before the database marks it sent, the next start sends that
// message again. A message repeats at most once this way. If marking a
// message sent fails while the bot keeps running, the outbox remembers the
// message and retries the mark without sending it again.
//
// A message that cannot be sent is retried after 15 seconds, then after
// twice as long each time, up to 15 minutes. After MaxAttempts, about six
// hours of failures, it is marked dead and an error is logged, so a deleted
// channel cannot hold a message forever. The limit counts tries and not the
// alert's age, so an alert held while the bot was muted or down gets them
// all. Sent and dead messages are deleted after a week.
type Outbox struct {
	// MaxAttempts is how many times an alert may fail before it is marked
	// dead.
	MaxAttempts int
	// RetryDelay is the first retry delay in seconds.
	RetryDelay float64
	// MaxRetryDelay caps the retry delay, in seconds.
	MaxRetryDelay float64
	// PollInterval is how long Run waits between passes when no alert is
	// saved.
	PollInterval time.Duration
	// KeepFinished is how many seconds sent and dead alerts are kept.
	KeepFinished float64
	// Now returns the Unix time in seconds. Tests replace it.
	Now func() float64

	db     *store.DB
	sender Sender
	logger *slog.Logger
	// flushMu lets one flush run at a time.
	flushMu sync.Mutex
	// sentMu guards sent.
	sentMu sync.Mutex
	// sent holds messages Discord accepted whose sent mark failed to save.
	sent map[int64]sentMark
}

// sentMark is what marking an alert sent saves.
type sentMark struct {
	at float64
	// auction is the posted message of an alert that shows a bid.
	auction *store.AuctionMessage
}

// New returns an outbox with the Python timings.
func New(db *store.DB, sender Sender, logger *slog.Logger) *Outbox {
	if logger == nil {
		logger = slog.Default()
	}
	return &Outbox{
		MaxAttempts:   DefaultMaxAttempts,
		RetryDelay:    DefaultRetryDelay,
		MaxRetryDelay: DefaultMaxRetryDelay,
		PollInterval:  DefaultPollInterval,
		KeepFinished:  DefaultKeepFinished,
		Now:           store.Now,
		db:            db,
		sender:        sender,
		logger:        logging.Named(logger, LoggerName),
		sent:          map[int64]sentMark{},
	}
}

// Flush sends the saved messages that are due. With dueOnly false it ignores
// retry delays. It returns the first database error.
func (o *Outbox) Flush(ctx context.Context, dueOnly bool) error {
	if o.sender.Muted() {
		// Keep the alerts saved. The next flush after unmute sends them.
		return nil
	}
	o.flushMu.Lock()
	defer o.flushMu.Unlock()
	if err := o.retrySentMarks(ctx); err != nil {
		return err
	}
	now := o.Now()
	due := now
	if !dueOnly {
		due = math.Inf(1)
	}
	pending, err := o.db.DueAlerts(ctx, due)
	if err != nil {
		return err
	}

	// DueAlerts returns rows in id order, and each group keeps it.
	type destination struct{ channel, thread int64 }
	var order []destination
	groups := map[destination][]store.PendingAlert{}
	for _, row := range pending {
		key := destination{row.ChannelID, row.ThreadID}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], row)
	}
	errs := make([]error, len(order))
	var wg sync.WaitGroup
	for i, key := range order {
		wg.Go(func() {
			errs[i] = o.deliverAll(ctx, groups[key])
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return o.db.Prune(ctx, now-o.KeepFinished)
}

func (o *Outbox) retrySentMarks(ctx context.Context) error {
	o.sentMu.Lock()
	defer o.sentMu.Unlock()
	for id, mark := range o.sent {
		if err := o.markSent(ctx, id, mark); err != nil {
			return err
		}
		delete(o.sent, id)
	}
	return nil
}

func (o *Outbox) markSent(ctx context.Context, id int64, mark sentMark) error {
	if mark.auction != nil {
		return o.db.MarkAuctionSent(ctx, id, mark.at, *mark.auction)
	}
	return o.db.MarkSent(ctx, id, mark.at)
}

// auctionMessage returns the record that later bids are edited into, or nil
// when the alert does not show a bid.
func (o *Outbox) auctionMessage(row store.PendingAlert, sent *discordgo.Message) *store.AuctionMessage {
	if row.Auction == nil {
		return nil
	}
	messageID, idErr := strconv.ParseInt(sent.ID, 10, 64)
	channelID, channelErr := strconv.ParseInt(sent.ChannelID, 10, 64)
	if err := errors.Join(idErr, channelErr); err != nil {
		o.logger.Error(fmt.Sprintf("Cannot follow the bids of auction %s.", row.Auction.AuctionID), "error", err)
		return nil
	}
	return &store.AuctionMessage{
		MessageID: messageID,
		ChannelID: channelID,
		AuctionID: row.Auction.AuctionID,
		Shown:     row.Auction.Bid,
		Embeds:    row.Embeds,
	}
}

func (o *Outbox) deliverAll(ctx context.Context, rows []store.PendingAlert) error {
	for _, row := range rows {
		if err := o.deliver(ctx, row); err != nil {
			if errors.Is(err, delivery.ErrMuted) {
				// Leave this row and the rest of its channel untouched.
				return nil
			}
			return err
		}
	}
	return nil
}

func (o *Outbox) deliver(ctx context.Context, row store.PendingAlert) error {
	// SendToChannel handles Discord errors. Treat any other error, such as a
	// dropped connection or a bad saved embed, as a failed send too, so the
	// alert backs off and expires instead of blocking its channel.
	result, sendErr := o.send(ctx, row)
	if errors.Is(sendErr, delivery.ErrMuted) {
		return sendErr
	}
	var permanent *delivery.PermanentError
	permanentFailure := errors.As(sendErr, &permanent)
	if sendErr != nil && !permanentFailure {
		if ctx.Err() != nil {
			// Shutdown cancelled the send. Python's task cancellation left
			// the row as it was, and so does this.
			return ctx.Err()
		}
		o.logger.Error(fmt.Sprintf("Cannot send an alert to channel %d or thread %s.", row.ChannelID, delivery.ThreadText(row.ThreadID)), "error", sendErr)
		result = nil
	}
	now := o.Now()
	attempts := row.Attempts + 1
	switch {
	case result != nil:
		mark := sentMark{at: now, auction: o.auctionMessage(row, result)}
		o.sentMu.Lock()
		o.sent[row.ID] = mark
		o.sentMu.Unlock()
		if err := o.markSent(ctx, row.ID, mark); err != nil {
			return err
		}
		o.sentMu.Lock()
		delete(o.sent, row.ID)
		o.sentMu.Unlock()
		return nil
	case permanentFailure:
		// An external server removed the bot's access. Retrying cannot help.
		return o.db.MarkDead(ctx, row.ID, attempts)
	case attempts >= o.MaxAttempts:
		o.logger.Error(fmt.Sprintf("Dropped an alert for channel %d or thread %s after %d failed sends.", row.ChannelID, delivery.ThreadText(row.ThreadID), attempts))
		return o.db.MarkDead(ctx, row.ID, attempts)
	default:
		delay := math.Min(o.RetryDelay*math.Pow(2, float64(min(row.Attempts, 10))), o.MaxRetryDelay)
		return o.db.MarkFailed(ctx, row.ID, attempts, now+delay)
	}
}

// send posts one saved alert. A panic in the send counts as a failed send,
// as Python caught every Exception here.
func (o *Outbox) send(ctx context.Context, row store.PendingAlert) (message *discordgo.Message, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			message, err = nil, fmt.Errorf("send panicked: %v", recovered)
		}
	}()
	list := make([]*discordgo.MessageEmbed, 0, len(row.Embeds))
	for i, raw := range row.Embeds {
		var embed *discordgo.MessageEmbed
		if err := json.Unmarshal(raw, &embed); err != nil {
			return nil, fmt.Errorf("decode embed %d of alert %d: %w", i, row.ID, err)
		}
		if embed == nil {
			return nil, fmt.Errorf("embed %d of alert %d is null", i, row.ID)
		}
		list = append(list, embed)
	}
	content := ""
	if row.Content != nil {
		content = *row.Content
	}
	return o.sender.SendToChannel(ctx, row.ChannelID, delivery.SendOptions{
		ThreadID: row.ThreadID,
		Content:  content,
		Embeds:   list, ImagePNG: row.ImagePNG,
		RaisePermanent: true,
		ReportMuted:    true,
	})
}

// Run sends saved alerts until ctx is cancelled. It wakes when a tracker
// saves alerts, and every PollInterval for retries.
func (o *Outbox) Run(ctx context.Context) {
	saved := o.db.AlertsSaved()
	for {
		select {
		case <-saved:
		default:
		}
		if err := o.Flush(ctx, true); err != nil && ctx.Err() == nil {
			o.logger.Error("Cannot deliver pending tracker alerts.", "error", err)
		}
		timer := time.NewTimer(o.PollInterval)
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
