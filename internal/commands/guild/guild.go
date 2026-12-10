// Package guild logs the bot joining and leaving servers, and members joining
// and leaving the dev server. It is the Go port of skypixel/commands/guild.py.
package guild

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
)

// LoggerName is the Python logger name of commands/guild.py.
const LoggerName string = "skypixel.commands.guild"

// cdn is disnake's Asset.BASE.
const cdn string = "https://cdn.discordapp.com"

// Action is a join or a leave. Python names it JoinLeave.
type Action int

const (
	// Join is a server or member join.
	Join Action = iota
	// Leave is a server or member leave.
	Leave
)

func (a Action) verb() string {
	if a == Join {
		return "joined"
	}
	return "left"
}

func (a Action) color() int {
	if a == Join {
		return constants.ColorCodes["a"]
	}
	return constants.ColorCodes["c"]
}

// Sender posts a message in a channel. *delivery.Deliverer implements it.
type Sender interface {
	SendToChannel(ctx context.Context, channelID int64, opts delivery.SendOptions) (*discordgo.Message, error)
}

// Guilds looks up cached servers. *discordgo.State implements it.
type Guilds interface {
	Guild(guildID string) (*discordgo.Guild, error)
}

// Deps are what the cog needs.
type Deps struct {
	Delivery Sender
	Guilds   Guilds
	// Logger is the skypixel.commands.guild logger. Nil uses slog.Default.
	Logger *slog.Logger
	// Now returns the current time. Nil uses time.Now.
	Now func() time.Time
}

// Cog logs joins and leaves. Python names it GuildCog.
type Cog struct {
	delivery Sender
	guilds   Guilds
	logger   *slog.Logger
	now      func() time.Time

	mu sync.Mutex
	// joined holds the dev server members who joined while the bot ran, by
	// user id. disnake cached exactly these members, since the bot does not
	// chunk servers, and a cached member's leave shows when they joined.
	// discordgo drops the member from its state before the leave hook runs,
	// so the cog keeps its own copy.
	joined map[string]*discordgo.Member
}

// New returns the cog.
func New(deps Deps) *Cog {
	logger := deps.Logger
	if logger == nil {
		logger = logging.Named(nil, LoggerName)
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	return &Cog{
		delivery: deps.Delivery,
		guilds:   deps.Guilds,
		logger:   logger,
		now:      now,
		joined:   map[string]*discordgo.Member{},
	}
}

// Register makes the cog for b and adds its event hooks.
func Register(b *bot.Bot) *Cog {
	cog := New(Deps{
		Delivery: b.Delivery,
		Guilds:   b.Session.State,
		Logger:   logging.Named(b.Root(), LoggerName),
	})
	b.OnMemberJoin(cog.MemberJoin)
	b.OnRawMemberRemove(cog.RawMemberRemove)
	b.OnGuildJoin(cog.GuildJoin)
	b.OnGuildRemove(cog.GuildRemove)
	return cog
}

// GuildJoin logs the bot joining a server. Python names it on_guild_join.
func (c *Cog) GuildJoin(ctx context.Context, guild *discordgo.Guild) error {
	return c.botJoinLeave(ctx, guild, Join)
}

// GuildRemove logs the bot leaving a server. Python names it
// on_guild_remove.
func (c *Cog) GuildRemove(ctx context.Context, guild *discordgo.Guild) error {
	return c.botJoinLeave(ctx, guild, Leave)
}

// BotJoinLeaveEmbed is the invite log embed for the bot joining or leaving
// a server.
func (c *Cog) BotJoinLeaveEmbed(guild *discordgo.Guild, action Action) *discordgo.MessageEmbed {
	embed := &discordgo.MessageEmbed{
		Type:      discordgo.EmbedTypeRich,
		Title:     fmt.Sprintf("Skypixel %s %s", action.verb(), guild.Name),
		Color:     action.color(),
		Timestamp: isoformat(c.now()),
	}
	if guild.Icon != "" {
		embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: guildIconURL(guild)}
	}
	creation := snowflakeTime(guild.ID).Unix()
	// guild.owner needs the owner in the member cache. The bot does not
	// chunk servers and has no presences intent, so a new server's owner is
	// almost never cached. owner_id is always known.
	owner := "`Unknown`"
	if parseID(guild.OwnerID) != 0 {
		owner = "<@" + guild.OwnerID + ">"
	}
	embed.Fields = []*discordgo.MessageEmbedField{
		{
			Name:   "Guild Info",
			Value:  fmt.Sprintf("**ID:** %s\n**Created:** <t:%d> (<t:%d:R>)", guild.ID, creation, creation),
			Inline: true,
		},
		{
			Name:   "Member Info",
			Value:  fmt.Sprintf("**Members:** %d\n**Owner:** %s", guild.MemberCount, owner),
			Inline: true,
		},
	}
	return embed
}

func (c *Cog) botJoinLeave(ctx context.Context, guild *discordgo.Guild, action Action) error {
	if guild == nil || len(guild.Members) == 0 {
		return nil
	}
	_, err := c.delivery.SendToChannel(ctx, constants.InviteLogChannel, delivery.SendOptions{Embed: c.BotJoinLeaveEmbed(guild, action)})
	return err
}

// MemberJoin logs a member joining the dev server. Python names it
// on_member_join.
func (c *Cog) MemberJoin(ctx context.Context, member *discordgo.Member) error {
	if member == nil || member.User == nil {
		return nil
	}
	guild, err := c.guilds.Guild(member.GuildID)
	if err != nil || guild == nil {
		return nil
	}
	if parseID(guild.ID) == constants.DevServerID {
		saved := *member
		c.mu.Lock()
		c.joined[member.User.ID] = &saved
		c.mu.Unlock()
	}
	return c.memberJoinLeave(ctx, member, guild, Join)
}

// RawMemberRemove logs a member leaving the dev server. It handles every
// leave, cached or not. Python names it on_raw_member_remove.
func (c *Cog) RawMemberRemove(ctx context.Context, event *discordgo.GuildMemberRemove) error {
	if event == nil || event.Member == nil || event.User == nil {
		return nil
	}
	guild, err := c.guilds.Guild(event.GuildID)
	if err != nil || guild == nil {
		return nil
	}
	c.mu.Lock()
	cached, ok := c.joined[event.User.ID]
	if ok && cached.GuildID == event.GuildID {
		delete(c.joined, event.User.ID)
	} else {
		cached = nil
	}
	c.mu.Unlock()
	var member *discordgo.Member
	if cached != nil {
		// The leave carries the user as Discord has it now, and the cached
		// member adds the server nickname, avatar, and join date.
		merged := *cached
		merged.User = event.User
		member = &merged
	} else {
		// A member who left is only a user when they were not cached, and
		// then the join date is unknown.
		member = &discordgo.Member{GuildID: event.GuildID, User: event.User}
	}
	return c.memberJoinLeave(ctx, member, guild, Leave)
}

// MemberJoinLeaveEmbed is the join log embed. A member with a zero
// JoinedAt is an uncached user.
func (c *Cog) MemberJoinLeaveEmbed(member *discordgo.Member, guild *discordgo.Guild, action Action) *discordgo.MessageEmbed {
	timestamp := c.now()
	if action == Leave && !member.JoinedAt.IsZero() {
		timestamp = member.JoinedAt
	}
	embed := &discordgo.MessageEmbed{
		Type:      discordgo.EmbedTypeRich,
		Color:     action.color(),
		Timestamp: isoformat(timestamp),
		Author: &discordgo.MessageEmbedAuthor{
			Name:    fmt.Sprintf("%s %s the server!", displayName(member), action.verb()),
			IconURL: displayAvatar(member),
		},
		Footer: &discordgo.MessageEmbedFooter{Text: guild.Name},
	}
	if guild.Icon != "" {
		embed.Footer.IconURL = guildIconURL(guild)
	}
	return embed
}

func (c *Cog) memberJoinLeave(ctx context.Context, member *discordgo.Member, guild *discordgo.Guild, action Action) error {
	if parseID(guild.ID) != constants.DevServerID {
		return nil
	}
	c.logger.Info(fmt.Sprintf("%s %s %s", member.User.Username, action.verb(), guild.Name))
	_, err := c.delivery.SendToChannel(ctx, constants.JoinLogChannel, delivery.SendOptions{
		Content: "<@" + member.User.ID + ">",
		Embed:   c.MemberJoinLeaveEmbed(member, guild, action),
	})
	return err
}

// displayName is disnake's Member.display_name: the server nickname, then
// the global name, then the username.
func displayName(member *discordgo.Member) string {
	if member.Nick != "" {
		return member.Nick
	}
	return member.User.DisplayName()
}

// displayAvatar is the URL of disnake's Member.display_avatar: the server
// avatar, then the user's avatar, then the default avatar.
func displayAvatar(member *discordgo.Member) string {
	if member.Avatar != "" {
		return cdn + "/guilds/" + member.GuildID + "/users/" + member.User.ID + "/avatars/" + member.Avatar + "." + imageFormat(member.Avatar) + "?size=1024"
	}
	return userAvatar(member.User)
}

// userAvatar is the URL of disnake's User.display_avatar.
func userAvatar(user *discordgo.User) string {
	if user.Avatar != "" {
		return cdn + "/avatars/" + user.ID + "/" + user.Avatar + "." + imageFormat(user.Avatar) + "?size=1024"
	}
	return cdn + "/embed/avatars/" + strconv.Itoa(user.DefaultAvatarIndex()) + ".png"
}

// guildIconURL is the URL of disnake's Guild.icon.
func guildIconURL(guild *discordgo.Guild) string {
	return cdn + "/icons/" + guild.ID + "/" + guild.Icon + "." + imageFormat(guild.Icon) + "?size=1024"
}

func imageFormat(hash string) string {
	if strings.HasPrefix(hash, "a_") {
		return "gif"
	}
	return "png"
}

// isoformat formats a time as Python's datetime.isoformat() in UTC, which
// disnake sends as the embed timestamp.
func isoformat(t time.Time) string {
	t = t.UTC().Truncate(time.Microsecond)
	text := t.Format("2006-01-02T15:04:05")
	if micro := t.Nanosecond() / 1000; micro != 0 {
		text += fmt.Sprintf(".%06d", micro)
	}
	return text + "+00:00"
}

// snowflakeTime is when a Discord id was made, like disnake's
// snowflake_time.
func snowflakeTime(id string) time.Time {
	value := parseID(id)
	return time.UnixMilli((value >> 22) + 1420070400000).UTC()
}

func parseID(id string) int64 {
	value, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0
	}
	return value
}
