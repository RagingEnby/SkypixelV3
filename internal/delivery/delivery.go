// Package delivery sends messages to a command user or a Discord channel. It
// is the Go port of skypixel/delivery.py.
package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
)

// LoggerName is the Python logger name that delivery log lines keep.
const LoggerName string = "skypixel.delivery"

// MutedFile is the file in the storage directory that mutes Discord output.
const MutedFile string = "muted"

// ErrMuted tells the outbox no delivery was attempted.
var ErrMuted = errors.New("Discord output is muted")

// ErrMessageGone means the message to edit, or its channel, was deleted.
var ErrMessageGone = errors.New("the Discord message no longer exists")

// Discord is the part of the Discord client that channel sends use.
// SessionDiscord adapts a discordgo session.
type Discord interface {
	// Channel returns a cached channel or thread, or nil when it is not cached.
	Channel(id int64) *discordgo.Channel
	// FetchChannel fetches a channel or thread from the API.
	FetchChannel(ctx context.Context, id int64) (*discordgo.Channel, error)
	// EditChannel updates a channel or thread over the API.
	EditChannel(ctx context.Context, id int64, edit *discordgo.ChannelEdit) (*discordgo.Channel, error)
	// SendMessage posts a message in a channel or thread.
	SendMessage(ctx context.Context, channelID int64, message *discordgo.MessageSend) (*discordgo.Message, error)
	// EditMessage edits one of the bot's messages. Parts of the message that
	// edit leaves out, such as its text and files, stay as they are.
	EditMessage(ctx context.Context, edit *discordgo.MessageEdit) (*discordgo.Message, error)
}

// SessionDiscord is the Discord interface on top of a discordgo session.
type SessionDiscord struct {
	Session *discordgo.Session
}

// Channel returns the channel or thread from the session state.
func (s SessionDiscord) Channel(id int64) *discordgo.Channel {
	if s.Session == nil || s.Session.State == nil {
		return nil
	}
	channel, err := s.Session.State.Channel(strconv.FormatInt(id, 10))
	if err != nil {
		return nil
	}
	// Gateway updates replace the cached struct in place. Snapshot it
	// while locked so resolving threads and sending need no state lock.
	s.Session.State.RLock()
	defer s.Session.State.RUnlock()
	snapshot := *channel
	if channel.ThreadMetadata != nil {
		metadata := *channel.ThreadMetadata
		snapshot.ThreadMetadata = &metadata
	}
	return &snapshot
}

// FetchChannel fetches a channel or thread over REST.
func (s SessionDiscord) FetchChannel(ctx context.Context, id int64) (*discordgo.Channel, error) {
	return s.Session.Channel(strconv.FormatInt(id, 10), discordgo.WithContext(ctx))
}

// EditChannel updates a channel or thread over REST.
func (s SessionDiscord) EditChannel(ctx context.Context, id int64, edit *discordgo.ChannelEdit) (*discordgo.Channel, error) {
	return s.Session.ChannelEdit(strconv.FormatInt(id, 10), edit, discordgo.WithContext(ctx))
}

// SendMessage posts a message over REST.
func (s SessionDiscord) SendMessage(ctx context.Context, channelID int64, message *discordgo.MessageSend) (*discordgo.Message, error) {
	return s.Session.ChannelMessageSendComplex(strconv.FormatInt(channelID, 10), message, discordgo.WithContext(ctx))
}

// EditMessage edits a message over REST. A rate limit comes back as a
// *discordgo.RateLimitError at once, whether Discord answers with it or
// discordgo already knows of it. discordgo would sleep it out, even past ctx,
// and Discord's limit on messages older than an hour can be long.
func (s SessionDiscord) EditMessage(ctx context.Context, edit *discordgo.MessageEdit) (*discordgo.Message, error) {
	// ChannelMessageEditComplex uses this bucket. Sends have another one.
	endpoint := discordgo.EndpointChannelMessage(edit.Channel, "")
	bucket := s.Session.Ratelimiter.GetBucket(endpoint)
	bucket.Lock()
	wait := s.Session.Ratelimiter.GetWaitTime(bucket, 1)
	bucket.Unlock()
	if wait > 0 {
		return nil, &discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{
			TooManyRequests: &discordgo.TooManyRequests{RetryAfter: wait}, URL: endpoint,
		}}
	}
	// A retry after a 502 could sleep in the bucket too. The caller retries.
	return s.Session.ChannelMessageEditComplex(edit, discordgo.WithContext(ctx),
		discordgo.WithRetryOnRatelimit(false), discordgo.WithRestRetries(0))
}

// PermanentError means Discord permanently rejected a channel send. Python
// names it PermanentDeliveryError.
type PermanentError struct {
	Err *discordgo.RESTError
}

func (e *PermanentError) Error() string {
	return HTTPErrorText(e.Err)
}

func (e *PermanentError) Unwrap() error {
	return e.Err
}

// HTTPErrorText formats a Discord REST error the way disnake's HTTPException
// does, for example "403 Forbidden (error code: 50013): Missing Permissions".
func HTTPErrorText(err *discordgo.RESTError) string {
	status := 0
	reason := ""
	if err.Response != nil {
		status = err.Response.StatusCode
		reason = strings.TrimPrefix(err.Response.Status, strconv.Itoa(status)+" ")
		if reason == "" || reason == err.Response.Status {
			reason = http.StatusText(status)
		}
	}
	code := 0
	message := string(err.ResponseBody)
	if err.Message != nil {
		code = err.Message.Code
		message = err.Message.Message
	} else if json.Valid(err.ResponseBody) {
		message = ""
	}
	text := fmt.Sprintf("%d %s (error code: %d)", status, reason, code)
	if message != "" {
		text += ": " + message
	}
	return text
}

// ThreadText formats a thread id for a log line. Zero means no thread, which
// Python printed as None.
func ThreadText(threadID int64) string {
	if threadID == 0 {
		return "None"
	}
	return strconv.FormatInt(threadID, 10)
}

// Deliverer sends messages to Discord channels and checks the mute flag.
type Deliverer struct {
	discord    Discord
	storageDir string
	logger     *slog.Logger
}

// New returns a Deliverer. An empty storageDir means output is never muted.
func New(discord Discord, storageDir string, logger *slog.Logger) *Deliverer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Deliverer{discord: discord, storageDir: storageDir, logger: logging.Named(logger, LoggerName)}
}

// Muted reports whether the storage directory holds the muted file. Python
// names it is_discord_muted.
func (d *Deliverer) Muted() bool {
	if d.storageDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(d.storageDir, MutedFile))
	return err == nil
}

// SendOptions are the optional parts of a channel send.
type SendOptions struct {
	ImagePNG []byte
	// ThreadID is the thread to post in. Zero posts in the channel itself.
	ThreadID int64
	// Content is the message text. Empty sends no text.
	Content string
	// Embed is fitted to Discord's limits in place, like Python's embed=.
	Embed *discordgo.MessageEmbed
	// Embeds are copied and fitted together, like Python's embeds=.
	Embeds []*discordgo.MessageEmbed
	// RaisePermanent returns a *PermanentError when an external server
	// rejects the send, instead of nil.
	RaisePermanent bool
	// ReportMuted distinguishes a suppressed send from a failed attempt.
	ReportMuted bool
}

// SendToChannel posts a message in a channel or one of its threads. It
// returns nil and no error when the output is muted, the target is missing,
// or Discord rejects the send, after logging why. Errors that are not
// Discord HTTP errors, such as a dropped connection, are returned.
func (d *Deliverer) SendToChannel(ctx context.Context, channelID int64, opts SendOptions) (*discordgo.Message, error) {
	threadID := opts.ThreadID
	if d.Muted() {
		if opts.ReportMuted {
			return nil, ErrMuted
		}
		d.logger.Warn(fmt.Sprintf("Discord output is muted; suppressed message to channel %d (thread %s).", channelID, ThreadText(threadID)))
		return nil, nil
	}
	channel := d.discord.Channel(channelID)
	var target *discordgo.Channel
	if threadID != 0 {
		if !isTextOrForum(channel) {
			d.logger.Warn(fmt.Sprintf("Cannot find the parent channel %d.", channelID))
			return nil, nil
		}
		target = d.cachedThread(channel, threadID)
		if target == nil {
			fetched, err := d.FetchThread(ctx, channelID, threadID)
			if err != nil {
				return nil, err
			}
			target = fetched
		}
	} else {
		if channel == nil {
			// A subscription can name an archived thread, which is missing
			// from the cache after a restart.
			fetched, err := d.discord.FetchChannel(ctx, channelID)
			if err == nil {
				channel = fetched
			} else if !isHTTPError(err) {
				return nil, err
			}
		}
		// A subscription can name a thread directly. The startup check in
		// internal/subscriptions accepts the same two types.
		if isTextOrThread(channel) {
			target = channel
		}
	}
	if target == nil {
		d.logger.Warn(fmt.Sprintf("Cannot find channel %d or thread %s.", channelID, ThreadText(threadID)))
		return nil, nil
	}
	message := &discordgo.MessageSend{Content: opts.Content}
	if opts.Embed != nil {
		embeds.Fit(opts.Embed)
		message.Embeds = []*discordgo.MessageEmbed{opts.Embed}
	}
	if opts.Embeds != nil {
		message.Embeds = embeds.FitAll(opts.Embeds)
	}
	targetID, err := strconv.ParseInt(target.ID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("channel %q has a bad id: %w", target.ID, err)
	}
	triedReopen := false
	if target.IsThread() && target.ThreadMetadata != nil && (target.ThreadMetadata.Archived || target.ThreadMetadata.Locked) {
		triedReopen = true
		if _, err := d.reopenThread(ctx, targetID, target.ThreadMetadata.Archived, target.ThreadMetadata.Locked); err != nil {
			return nil, err
		}
	}
	send := func() (*discordgo.Message, error) {
		// A retry must start with a fresh reader.
		if len(opts.ImagePNG) > 0 {
			message.Files = []*discordgo.File{{Name: "matches.png", ContentType: "image/png", Reader: bytes.NewReader(opts.ImagePNG)}}
		}
		return d.discord.SendMessage(ctx, targetID, message)
	}
	sent, err := send()
	if err == nil {
		return sent, nil
	}
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) {
		return nil, err
	}
	if !triedReopen && target.IsThread() && isThreadClosedError(restErr) {
		reopened, reopenErr := d.reopenStaleThread(ctx, targetID, restErr)
		if reopenErr != nil {
			return nil, reopenErr
		}
		if reopened {
			sent, err = send()
			if err == nil {
				return sent, nil
			}
			if !errors.As(err, &restErr) {
				return nil, err
			}
		}
	}
	status := 0
	if restErr.Response != nil {
		status = restErr.Response.StatusCode
	}
	if status == http.StatusForbidden || status == http.StatusNotFound {
		if !isExternalGuild(target) {
			// A permission mistake in the bot's own server can be fixed, so
			// the outbox keeps the alert and retries it.
			d.logger.Error(fmt.Sprintf("Cannot send to channel %d or thread %s.", channelID, ThreadText(threadID)), "error", err)
			return nil, nil
		}
		d.logger.Warn(fmt.Sprintf("Cannot send to external channel %d or thread %s: %s", channelID, ThreadText(threadID), HTTPErrorText(restErr)))
		if opts.RaisePermanent {
			return nil, &PermanentError{Err: restErr}
		}
		return nil, nil
	}
	d.logger.Error(fmt.Sprintf("Cannot send to channel %d or thread %s.", channelID, ThreadText(threadID)), "error", err)
	return nil, nil
}

// EditEmbeds replaces the embeds of a message the bot sent. channelID is the
// thread's ID for a message in a thread. Unlike a send, it does not reopen an
// archived thread; Discord rejects the edit until the thread is open again.
func (d *Deliverer) EditEmbeds(ctx context.Context, channelID, messageID int64, list []*discordgo.MessageEmbed) error {
	if d.Muted() {
		return ErrMuted
	}
	edit := discordgo.NewMessageEdit(strconv.FormatInt(channelID, 10), strconv.FormatInt(messageID, 10))
	_, err := d.discord.EditMessage(ctx, edit.SetEmbeds(embeds.FitAll(list)))
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) {
		if restErr.Response != nil && restErr.Response.StatusCode == http.StatusNotFound {
			return ErrMessageGone
		}
		return errors.New(HTTPErrorText(restErr))
	}
	return err
}

// cachedThread returns a cached thread anywhere in the parent's server, like
// disnake's TextChannel.get_thread.
func (d *Deliverer) cachedThread(parent *discordgo.Channel, threadID int64) *discordgo.Channel {
	thread := d.discord.Channel(threadID)
	if thread == nil || !thread.IsThread() || thread.GuildID != parent.GuildID {
		return nil
	}
	return thread
}

// reopenThread clears archived and/or locked on a thread before sending. It
// reports whether the edit succeeded. Discord HTTP errors are logged and
// suppressed so the caller can decide whether to try sending anyway; other
// errors, such as a lost connection, are returned.
func (d *Deliverer) reopenThread(ctx context.Context, threadID int64, archived, locked bool) (bool, error) {
	if !archived && !locked {
		return false, nil
	}
	edit := &discordgo.ChannelEdit{}
	if archived {
		f := false
		edit.Archived = &f
	}
	if locked {
		f := false
		edit.Locked = &f
	}
	_, err := d.discord.EditChannel(ctx, threadID, edit)
	if err == nil {
		return true, nil
	}
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) {
		return false, err
	}
	// If Discord rejects unlocking in the same request as unarchiving, fall
	// back to unarchiving first and then unlocking.
	if archived && locked && restErrorCode(restErr) == discordgo.ErrCodePerformedOperationOnArchivedThread {
		if ok, err := d.reopenThread(ctx, threadID, true, false); err != nil || !ok {
			return false, err
		}
		return d.reopenThread(ctx, threadID, false, true)
	}
	d.logger.Warn(fmt.Sprintf("Cannot %s thread %d: %s", reopenAction(archived, locked), threadID, HTTPErrorText(restErr)))
	return false, nil
}

// reopenStaleThread handles a cached thread whose metadata was stale when
// SendMessage reported it archived or locked.
func (d *Deliverer) reopenStaleThread(ctx context.Context, threadID int64, sendErr *discordgo.RESTError) (bool, error) {
	archived := restErrorCode(sendErr) == discordgo.ErrCodePerformedOperationOnArchivedThread
	locked := restErrorCode(sendErr) == discordgo.ErrCodeThreadIsLocked
	fetched, err := d.discord.FetchChannel(ctx, threadID)
	if err != nil {
		if !isHTTPError(err) {
			return false, err
		}
	} else if fetched != nil && fetched.ThreadMetadata != nil {
		archived = archived || fetched.ThreadMetadata.Archived
		locked = locked || fetched.ThreadMetadata.Locked
	}
	return d.reopenThread(ctx, threadID, archived, locked)
}

func reopenAction(archived, locked bool) string {
	switch {
	case archived && locked:
		return "unlock and unarchive"
	case archived:
		return "unarchive"
	default:
		return "unlock"
	}
}

func restErrorCode(err *discordgo.RESTError) int {
	if err == nil || err.Message == nil {
		return 0
	}
	return err.Message.Code
}

func isThreadClosedError(err *discordgo.RESTError) bool {
	code := restErrorCode(err)
	return code == discordgo.ErrCodePerformedOperationOnArchivedThread ||
		code == discordgo.ErrCodeThreadIsLocked
}

// FetchThread fetches a thread that is missing from the cache. After a
// restart the cache holds only active threads. An archived thread has to be
// fetched before SendToChannel can unarchive and post to it. It returns nil
// when Discord answers with an HTTP error or the channel is not a thread of
// channelID. Other errors, such as a lost connection, are returned, as
// Python's fetch_thread suppressed only disnake.HTTPException.
func (d *Deliverer) FetchThread(ctx context.Context, channelID int64, threadID int64) (*discordgo.Channel, error) {
	thread, err := d.discord.FetchChannel(ctx, threadID)
	if err != nil {
		if isHTTPError(err) {
			return nil, nil
		}
		return nil, err
	}
	if thread == nil || !thread.IsThread() {
		return nil, nil
	}
	if thread.ParentID != strconv.FormatInt(channelID, 10) {
		return nil, nil
	}
	return thread, nil
}

func isTextOrForum(channel *discordgo.Channel) bool {
	if channel == nil {
		return false
	}
	switch channel.Type {
	case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews, discordgo.ChannelTypeGuildForum:
		return true
	}
	return false
}

func isTextOrThread(channel *discordgo.Channel) bool {
	if channel == nil {
		return false
	}
	switch channel.Type {
	case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews:
		return true
	}
	return channel.IsThread()
}

func isExternalGuild(target *discordgo.Channel) bool {
	guildID, err := strconv.ParseInt(target.GuildID, 10, 64)
	return err == nil && guildID != constants.DevServerID
}

func isHTTPError(err error) bool {
	var restErr *discordgo.RESTError
	return errors.As(err, &restErr)
}

// Responder is the part of an application command or component interaction
// that Respond uses. The bot package's Interaction implements it.
type Responder interface {
	// ResponseDone reports whether the interaction has its initial response.
	ResponseDone() bool
	// SendMessage sends the initial response as a message.
	SendMessage(ctx context.Context, data *discordgo.InteractionResponseData) error
	// OriginalResponse fetches the initial response message.
	OriginalResponse(ctx context.Context) (*discordgo.Message, error)
	// DeleteOriginal deletes the initial response message.
	DeleteOriginal(ctx context.Context) error
	// Followup sends a followup message.
	Followup(ctx context.Context, params *discordgo.WebhookParams) (*discordgo.Message, error)
}

// Respond shows an embed to the user of an interaction. Ephemeral messages
// are visible only to that user.
func Respond(ctx context.Context, inter Responder, embed *discordgo.MessageEmbed, ephemeral bool) error {
	embeds.Fit(embed)
	var flags discordgo.MessageFlags
	if ephemeral {
		flags = discordgo.MessageFlagsEphemeral
	}
	if !inter.ResponseDone() {
		return inter.SendMessage(ctx, &discordgo.InteractionResponseData{
			Embeds: []*discordgo.MessageEmbed{embed},
			Flags:  flags,
		})
	}
	if ephemeral {
		// The first followup replaces the public "thinking" message and is
		// public too. Delete that placeholder so this message can be private.
		original, err := inter.OriginalResponse(ctx)
		if err == nil && original.Flags&discordgo.MessageFlagsLoading != 0 {
			err = inter.DeleteOriginal(ctx)
		}
		if err != nil && !isHTTPError(err) {
			return err
		}
	}
	_, err := inter.Followup(ctx, &discordgo.WebhookParams{
		Embeds: []*discordgo.MessageEmbed{embed},
		Flags:  flags,
	})
	return err
}

// SendError shows an error to the user who ran the command, and to nobody
// else. Each argument becomes one line of the description.
func SendError(ctx context.Context, inter Responder, title string, args ...any) error {
	return Respond(ctx, inter, embeds.MakeError(title, args...), true)
}
