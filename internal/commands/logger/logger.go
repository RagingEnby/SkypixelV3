// Package logger logs command use, command errors, and direct messages to
// the dev server. It is the Go port of skypixel/commands/logger.py.
package logger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// LoggerName is the Python logger name of commands/logger.py.
const LoggerName string = "skypixel.commands.logger"

// NoticeTracker is the state that remembers who got the DM notice.
const NoticeTracker string = "dmnotices"

// DMNotice tells a user that the owner reads their DMs.
const DMNotice string = "Messages you send to Skypixel are forwarded to its owner, @ragingenby. " +
	"Use slash commands to use the bot."

// traceLimit is how many code points of the error trace the error log keeps.
const traceLimit int = 3500

// cdn is disnake's Asset.BASE.
const cdn string = "https://cdn.discordapp.com"

// Sender posts a message in a channel. *delivery.Deliverer implements it.
type Sender interface {
	// Muted reports whether Discord output is muted.
	Muted() bool
	SendToChannel(ctx context.Context, channelID int64, opts delivery.SendOptions) (*discordgo.Message, error)
}

// DMs sends text in a DM channel.
type DMs interface {
	SendDM(ctx context.Context, channelID string, content string) error
}

// SessionDMs sends DMs through a discordgo session.
type SessionDMs struct {
	Session *discordgo.Session
}

// SendDM posts content in the channel.
func (s SessionDMs) SendDM(ctx context.Context, channelID string, content string) error {
	_, err := s.Session.ChannelMessageSend(channelID, content, discordgo.WithContext(ctx))
	return err
}

// Deps are what the cog needs.
type Deps struct {
	Delivery Sender
	Guilds   bot.Guilds
	DMs      DMs
	// DB holds the dmnotices state.
	DB *store.DB
	// Secrets are cut from error reports: the bot token and MongoDB URI.
	Secrets []string
	// Logger is the skypixel.commands.logger logger. Nil uses slog.Default.
	Logger *slog.Logger
}

// Cog logs commands, command errors, and DMs. Python names it LoggerCog.
type Cog struct {
	delivery Sender
	guilds   bot.Guilds
	dms      DMs
	notices  *store.State[bool]
	secrets  []string
	logger   *slog.Logger
	// trace formats an error for the error log. Tests replace it.
	trace func(err error) string

	mu sync.Mutex
	// sending holds users whose notice is being sent, so two quick DMs send
	// it once.
	sending map[string]bool
}

// New loads the dmnotices state and returns the cog.
func New(ctx context.Context, deps Deps) (*Cog, error) {
	notices, err := store.NewState[bool](ctx, deps.DB, NoticeTracker)
	if err != nil {
		return nil, fmt.Errorf("load the DM notice state: %w", err)
	}
	logger := deps.Logger
	if logger == nil {
		logger = logging.Named(nil, LoggerName)
	}
	return &Cog{
		delivery: deps.Delivery,
		guilds:   deps.Guilds,
		dms:      deps.DMs,
		notices:  notices,
		secrets:  deps.Secrets,
		logger:   logger,
		trace:    formatTrace,
		sending:  map[string]bool{},
	}, nil
}

// Register makes the cog for b and adds its hooks: the slash command log,
// the slash and message command error handlers, and the DM log.
func Register(ctx context.Context, b *bot.Bot) (*Cog, error) {
	cog, err := New(ctx, Deps{
		Delivery: b.Delivery,
		Guilds:   b.Session.State,
		DMs:      SessionDMs{Session: b.Session},
		DB:       b.DB,
		Secrets:  []string{b.Settings.BotToken, b.Settings.MongoDBURI},
		Logger:   logging.Named(b.Root(), LoggerName),
	})
	if err != nil {
		return nil, err
	}
	b.OnCommand(discordgo.ChatApplicationCommand, func(ctx context.Context, inter *bot.Interaction) error {
		return cog.SlashCommand(ctx, inter.Interaction)
	})
	onError := func(ctx context.Context, inter *bot.Interaction, err error) error {
		return cog.CommandError(ctx, inter.Interaction, inter, err)
	}
	b.OnCommandError(discordgo.ChatApplicationCommand, onError)
	b.OnCommandError(discordgo.MessageApplicationCommand, onError)
	b.OnMessage(cog.Message)
	return cog, nil
}

// SlashCommand logs a slash command use. Python names it on_slash_command.
func (c *Cog) SlashCommand(ctx context.Context, inter *discordgo.Interaction) error {
	c.logger.Info(fmt.Sprintf("%s used %s", author(inter).Username, PrettifyCommand(inter)))
	_, err := c.delivery.SendToChannel(ctx, constants.CommandLogChannel, delivery.SendOptions{Embed: c.CommandLogEmbed(inter)})
	return err
}

// CommandError reports a command error. A failed check tells the user why.
// Anything else goes to the error log, and the user gets a generic error.
// Python names it on_slash_command_error and on_message_command_error.
func (c *Cog) CommandError(ctx context.Context, inter *discordgo.Interaction, resp delivery.Responder, err error) error {
	original := err
	var invoke *bot.InvokeError
	if errors.As(err, &invoke) {
		original = invoke.Err
	}
	var failure *bot.CheckFailure
	if errors.As(original, &failure) {
		return delivery.Respond(ctx, resp, CheckErrorEmbed(failure), true)
	}
	secrets := c.secrets
	// Ignore single-character placeholders in replayed interactions. URL
	// redaction still applies regardless of token length.
	if len(inter.Token) > 1 {
		secrets = append(slices.Clip(secrets), inter.Token)
	}
	message := logging.Redact(original.Error(), secrets)
	trace := logging.Redact(c.trace(original), secrets)
	c.logger.Error(fmt.Sprintf("Command %s failed.", inter.ApplicationCommandData().Name), "error", errors.New(message))
	_, sendErr := c.delivery.SendToChannel(ctx, constants.ErrorLogChannel, delivery.SendOptions{
		Content: fmt.Sprintf("<@%d>", constants.OwnerID),
		Embeds:  c.errorLogEmbeds(inter, message, trace),
	})
	if sendErr != nil {
		return sendErr
	}
	return delivery.Respond(ctx, resp, embeds.MakeError(
		"Unknown Error",
		"An error occurred while processing your command. Please contact @ragingenby for support.",
	), true)
}

// errorLogEmbeds are the command log embed and the error with its trace.
func (c *Cog) errorLogEmbeds(inter *discordgo.Interaction, message, trace string) []*discordgo.MessageEmbed {
	return []*discordgo.MessageEmbed{
		c.CommandLogEmbed(inter),
		embeds.MakeError(
			"Unknown Error",
			message,
			"\n```py\n"+lastRunes(trace, traceLimit)+"```",
		),
	}
}

// formatTrace stands in for Python's traceback. Go errors carry no stack,
// so the trace is the error's type and text, like a traceback's last line.
// A recovered panic shows its stack first and its value last, in a
// traceback's order, so the cut to the last 3500 code points keeps the value.
func formatTrace(err error) string {
	var panicked *bot.PanicError
	if errors.As(err, &panicked) {
		return fmt.Sprintf("%s\npanic: %v\n", panicked.Stack, panicked.Value)
	}
	return fmt.Sprintf("%T: %s\n", err, err.Error())
}

// CheckErrorEmbed is the error a user sees when a check blocks a command.
func CheckErrorEmbed(failure *bot.CheckFailure) *discordgo.MessageEmbed {
	switch failure.Reason {
	case bot.DevServerUnavailable:
		return embeds.MakeError(
			"Unable to Verify Patreon Membership",
			"I could not verify your Patreon membership. Please contact @ragingenby for support.",
		)
	case bot.UserNotInDevServer:
		return embeds.MakeError(
			"Not In Dev Server",
			"Join [RagingEnby's Dev Server]("+constants.DiscordInvite+") to use user commands.",
		)
	case bot.UserNotAPatron:
		return embeds.MakeError(
			"Patron Only",
			"User-installed commands require a [Patreon membership]("+constants.PatreonURL+"). Membership costs $5/month.",
		)
	}
	return embeds.MakeError("Not Allowed", "You are not allowed to use this command.")
}

// PrettifyCommand writes a command use as "/name sub option:value".
// A command without options keeps the trailing space, as in Python.
func PrettifyCommand(inter *discordgo.Interaction) string {
	data := inter.ApplicationCommandData()
	return "/" + data.Name + " " + strings.Join(prettifyParams(data.Options, data.Resolved), " ")
}

func prettifyParams(options []*discordgo.ApplicationCommandInteractionDataOption, resolved *discordgo.ApplicationCommandInteractionDataResolved) []string {
	params := make([]string, 0, len(options))
	for _, option := range options {
		if option.Type == discordgo.ApplicationCommandOptionSubCommand || option.Type == discordgo.ApplicationCommandOptionSubCommandGroup {
			params = append(params, option.Name)
			params = append(params, prettifyParams(option.Options, resolved)...)
			continue
		}
		params = append(params, option.Name+":"+optionText(option, resolved))
	}
	return params
}

// optionText is str() of the value disnake made for an option.
func optionText(option *discordgo.ApplicationCommandInteractionDataOption, resolved *discordgo.ApplicationCommandInteractionDataResolved) string {
	switch value := option.Value.(type) {
	case bool:
		if value {
			return "True"
		}
		return "False"
	case float64:
		// Python's json module reads a number without a fraction as an int.
		// discordgo reads every number as a float.
		if value == math.Trunc(value) && math.Abs(value) < 1e16 {
			return strconv.FormatInt(int64(value), 10)
		}
		return format.PyFloat(value)
	case string:
		if text, ok := resolvedText(option.Type, value, resolved); ok {
			return text
		}
		return value
	case nil:
		return "None"
	default:
		return fmt.Sprint(value)
	}
}

// resolvedText is str() of the user, role, channel, or attachment an
// option points at.
func resolvedText(kind discordgo.ApplicationCommandOptionType, id string, resolved *discordgo.ApplicationCommandInteractionDataResolved) (string, bool) {
	if resolved == nil {
		return "", false
	}
	switch kind {
	case discordgo.ApplicationCommandOptionUser:
		if user, ok := resolved.Users[id]; ok {
			return userText(user), true
		}
	case discordgo.ApplicationCommandOptionMentionable:
		if user, ok := resolved.Users[id]; ok {
			return userText(user), true
		}
		if role, ok := resolved.Roles[id]; ok {
			return role.Name, true
		}
	case discordgo.ApplicationCommandOptionRole:
		if role, ok := resolved.Roles[id]; ok {
			return role.Name, true
		}
	case discordgo.ApplicationCommandOptionChannel:
		if channel, ok := resolved.Channels[id]; ok && channel.Name != "" {
			return channel.Name, true
		}
	case discordgo.ApplicationCommandOptionAttachment:
		if attachment, ok := resolved.Attachments[id]; ok {
			return attachment.URL, true
		}
	}
	return "", false
}

// userText is str() of a disnake User.
func userText(user *discordgo.User) string {
	if user.Discriminator == "" || user.Discriminator == "0" {
		return user.Username
	}
	return user.Username + "#" + user.Discriminator
}

// CommandLogEmbed is the command log entry for an interaction.
func (c *Cog) CommandLogEmbed(inter *discordgo.Interaction) *discordgo.MessageEmbed {
	user := author(inter)
	embed := &discordgo.MessageEmbed{
		Type:      discordgo.EmbedTypeRich,
		Title:     PrettifyCommand(inter),
		Color:     constants.DefaultEmbedColor,
		Timestamp: snowflakeISO(inter.ID),
		Author: &discordgo.MessageEmbedAuthor{
			Name:    fmt.Sprintf("%s (%s)", user.Username, user.ID),
			IconURL: interactionAvatar(inter),
			URL:     "https://discord.com/users/" + user.ID,
		},
	}
	if inter.GuildID != "" {
		if guild, err := bot.GuildInfo(c.guilds, inter.GuildID); err == nil && guild != nil {
			embed.Footer = &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("%s (%s)", guild.Name, guild.ID)}
			if guild.Icon != "" {
				embed.Footer.IconURL = cdn + "/icons/" + guild.ID + "/" + guild.Icon + "." + imageFormat(guild.Icon) + "?size=1024"
			}
		}
	}
	return embeds.Fit(embed)
}

// Message logs a DM and tells the user once that the owner reads DMs.
// Python names it on_message.
func (c *Cog) Message(ctx context.Context, message *discordgo.Message) error {
	if message == nil || message.Author == nil || message.Author.Bot || message.GuildID != "" {
		return nil
	}
	if message.Content == "" && len(message.Attachments) == 0 {
		return nil
	}
	c.logger.Info(fmt.Sprintf("DM received from %s.", message.Author.Username))
	if _, err := c.delivery.SendToChannel(ctx, constants.DMLogChannel, delivery.SendOptions{Embed: DMLogEmbed(message)}); err != nil {
		return err
	}
	return c.sendNotice(ctx, message)
}

// DMLogEmbed is the DM log entry for a message.
func DMLogEmbed(message *discordgo.Message) *discordgo.MessageEmbed {
	embed := &discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Description: message.Content,
		Timestamp:   snowflakeISO(message.ID),
		// A DM author is a user, whose color is always 0, so the default
		// color always applies.
		Color: constants.DefaultEmbedColor,
		Author: &discordgo.MessageEmbedAuthor{
			Name:    fmt.Sprintf("%s (%s)", message.Author.DisplayName(), message.Author.ID),
			IconURL: userAvatar(message.Author),
		},
	}
	// Link attachments instead of uploading copies. The links stay on
	// Discord's servers, so the log never holds files the user deleted.
	// Each link gets its own field. Signed CDN links are about 200
	// characters, so a few in one field would pass the 1024 limit and be cut.
	for _, attachment := range message.Attachments {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: attachment.Filename, Value: attachment.URL})
	}
	// Fit cuts fields before the description, so a long Nitro DM with many
	// attachments would lose links. Cut the text first instead.
	if excess := embeds.Len(embed) - embeds.MaxLength; excess > 0 && embed.Description != "" {
		embed.Description = embeds.Truncate(embed.Description, max(0, utf8.RuneCountInString(embed.Description)-excess))
	}
	return embed
}

// sendNotice tells each user once that the bot's owner can read their DMs.
// While the bot is muted it sends nothing, and the user gets the notice with
// their next message after the mute.
func (c *Cog) sendNotice(ctx context.Context, message *discordgo.Message) error {
	if c.delivery.Muted() {
		return nil
	}
	key := message.Author.ID
	c.mu.Lock()
	if c.notices.Has(key) || c.sending[key] {
		c.mu.Unlock()
		return nil
	}
	c.sending[key] = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.sending, key)
		c.mu.Unlock()
	}()
	if err := c.dms.SendDM(ctx, message.ChannelID, DMNotice); err != nil {
		var restErr *discordgo.RESTError
		if !errors.As(err, &restErr) {
			return err
		}
		c.logger.Warn(fmt.Sprintf("Cannot send the DM notice to %s.", message.Author.Username))
		return nil
	}
	_, err := c.notices.SetAndSave(ctx, key, true, store.SetOptions[bool]{})
	return err
}

// author is the user who made the interaction, in a server or a DM.
func author(inter *discordgo.Interaction) *discordgo.User {
	if inter.Member != nil && inter.Member.User != nil {
		return inter.Member.User
	}
	if inter.User != nil {
		return inter.User
	}
	return &discordgo.User{}
}

// interactionAvatar is the URL of disnake's display_avatar for the
// interaction's author: the server avatar of a member first.
func interactionAvatar(inter *discordgo.Interaction) string {
	if member := inter.Member; member != nil && member.User != nil && member.Avatar != "" {
		return cdn + "/guilds/" + inter.GuildID + "/users/" + member.User.ID + "/avatars/" + member.Avatar + "." + imageFormat(member.Avatar) + "?size=1024"
	}
	return userAvatar(author(inter))
}

// userAvatar is the URL of disnake's User.display_avatar.
func userAvatar(user *discordgo.User) string {
	if user.Avatar != "" {
		return cdn + "/avatars/" + user.ID + "/" + user.Avatar + "." + imageFormat(user.Avatar) + "?size=1024"
	}
	return cdn + "/embed/avatars/" + strconv.Itoa(user.DefaultAvatarIndex()) + ".png"
}

func imageFormat(hash string) string {
	if strings.HasPrefix(hash, "a_") {
		return "gif"
	}
	return "png"
}

// snowflakeISO is disnake's created_at of a Discord id in isoformat, or ""
// for an id that does not parse.
func snowflakeISO(id string) string {
	value, err := strconv.ParseInt(id, 10, 64)
	if err != nil || value <= 0 {
		return ""
	}
	created := time.UnixMilli((value >> 22) + 1420070400000).UTC()
	text := created.Format("2006-01-02T15:04:05")
	if micro := created.Nanosecond() / 1000; micro != 0 {
		text += fmt.Sprintf(".%06d", micro)
	}
	return text + "+00:00"
}

// lastRunes returns the last n code points of text, like Python's text[-n:].
func lastRunes(text string, n int) string {
	count := utf8.RuneCountInString(text)
	if count <= n {
		return text
	}
	skip := count - n
	for i := range text {
		if skip == 0 {
			return text[i:]
		}
		skip--
	}
	return ""
}
