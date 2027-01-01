package subscriptions

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Cache is the part of the Discord cache that ChannelProblems reads.
// StateCache implements it over discordgo's state.
type Cache interface {
	// Channel returns a cached channel or thread, or nil.
	Channel(id int64) *discordgo.Channel
	// GuildName returns the cached guild's name, or "" when it is unknown.
	GuildName(guildID string) string
	// BotPermissions returns the bot's permissions in the channel. It
	// reports false when the bot's own member is not cached.
	BotPermissions(channel *discordgo.Channel) (int64, bool)
}

// Permission bits that disnake's permission resolution uses.
const (
	permAllChannel int64 = 8572890886176593
	permAll        int64 = 8584986789675007
	permVoice      int64 = 39582484660992
	// Timed out members keep only View Channel and Read Message History.
	permTimeoutMask int64 = discordgo.PermissionViewChannel | discordgo.PermissionReadMessageHistory
	// Lost along with Send Messages, or Send Messages in Threads in a
	// thread: TTS, voice messages, polls, mention everyone, embed links,
	// and attach files.
	permNeedsSend int64 = discordgo.PermissionSendTTSMessages | 1<<46 | 1<<49 |
		discordgo.PermissionMentionEveryone | discordgo.PermissionEmbedLinks | discordgo.PermissionAttachFiles
)

// IsTextChannel reports whether disnake would make the channel a
// TextChannel, which covers text and announcement channels.
func IsTextChannel(channel *discordgo.Channel) bool {
	return channel.Type == discordgo.ChannelTypeGuildText || channel.Type == discordgo.ChannelTypeGuildNews
}

type requirement struct {
	label string
	bit   int64
}

// ChannelProblems describes each subscribed channel the bot cannot find,
// view, or post to.
func ChannelProblems(cache Cache, subscriptions *Subscriptions) []string {
	var order []int64
	sections := map[int64][]string{}
	for _, section := range subscriptions.Sections() {
		for _, channel := range section.Channels {
			if _, seen := sections[channel.ID]; !seen {
				order = append(order, channel.ID)
			}
			sections[channel.ID] = append(sections[channel.ID], section.Name)
		}
	}
	var problems []string
	for _, id := range order {
		where := fmt.Sprintf("channel %d (%s)", id, strings.Join(sections[id], ", "))
		channel := cache.Channel(id)
		if channel == nil {
			// Archived threads are not cached after a restart, but sending to
			// one still works, since delivery fetches it.
			problems = append(problems, where+": the bot cannot find it, or it is an archived thread")
			continue
		}
		if !IsTextChannel(channel) && !channel.IsThread() {
			// Delivery posts only to these two kinds.
			problems = append(problems, where+": it is not a text channel or thread")
			continue
		}
		guildName := cache.GuildName(channel.GuildID)
		permissions, cached := cache.BotPermissions(channel)
		if !cached {
			problems = append(problems, fmt.Sprintf("%s: the bot is not cached as a member of %s", where, guildName))
			continue
		}
		send := requirement{"Send Messages", discordgo.PermissionSendMessages}
		if channel.IsThread() {
			send = requirement{"Send Messages in Threads", discordgo.PermissionSendMessagesInThreads}
		}
		var missing []string
		for _, need := range []requirement{{"View Channel", discordgo.PermissionViewChannel}, send, {"Embed Links", discordgo.PermissionEmbedLinks}} {
			if permissions&need.bit == 0 {
				missing = append(missing, need.label)
			}
		}
		if len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("%s in %s: missing %s", where, guildName, strings.Join(missing, ", ")))
		}
	}
	return problems
}

// CheckChannels logs a warning for each subscribed channel the bot cannot
// use.
func CheckChannels(cache Cache, subscriptions *Subscriptions, logger *slog.Logger) {
	for _, problem := range ChannelProblems(cache, subscriptions) {
		logger.Warn(fmt.Sprintf("Alert subscription problem: %s.", problem))
	}
}

// StateCache reads discordgo's state for ChannelProblems.
type StateCache struct {
	State *discordgo.State
}

// Channel returns a cached channel or thread.
func (c StateCache) Channel(id int64) *discordgo.Channel {
	channel, err := c.State.Channel(fmt.Sprint(id))
	if err != nil {
		return nil
	}
	c.State.RLock()
	defer c.State.RUnlock()
	snapshot := *channel
	return &snapshot
}

// GuildName returns the cached guild's name.
func (c StateCache) GuildName(guildID string) string {
	guild, err := c.State.Guild(guildID)
	if err != nil {
		return ""
	}
	c.State.RLock()
	defer c.State.RUnlock()
	return guild.Name
}

// BotPermissions resolves the bot's permissions in the channel.
func (c StateCache) BotPermissions(channel *discordgo.Channel) (int64, bool) {
	c.State.RLock()
	user := c.State.User
	c.State.RUnlock()
	if user == nil {
		return 0, false
	}
	guild, err := c.State.Guild(channel.GuildID)
	if err != nil {
		return 0, false
	}
	member, err := c.State.Member(channel.GuildID, user.ID)
	if err != nil {
		return 0, false
	}
	var parent *discordgo.Channel
	if channel.IsThread() {
		parent, _ = c.State.Channel(channel.ParentID)
	}
	c.State.RLock()
	defer c.State.RUnlock()
	return ResolvePermissions(guild, channel, parent, member, time.Now()), true
}

// ResolvePermissions computes a member's permissions in a channel or thread
// the way disnake's permissions_for does, including the implicit denials:
// no View Channel removes every channel permission, and no Send Messages
// removes Embed Links and the other sending permissions. A thread uses its
// parent's permissions; with no parent it has none.
func ResolvePermissions(guild *discordgo.Guild, channel, parent *discordgo.Channel, member *discordgo.Member, now time.Time) int64 {
	if channel.IsThread() {
		if parent == nil {
			return 0
		}
		base := guildChannelPermissions(guild, parent, member, now)
		if base&discordgo.PermissionSendMessagesInThreads == 0 {
			base &^= permNeedsSend
		}
		if base&discordgo.PermissionViewChannel == 0 {
			base &^= permAllChannel
		}
		return base
	}
	base := guildChannelPermissions(guild, channel, member, now)
	if base&discordgo.PermissionSendMessages == 0 {
		base &^= permNeedsSend
	}
	if base&discordgo.PermissionViewChannel == 0 {
		base &^= permAllChannel
	}
	if IsTextChannel(channel) {
		base &^= permVoice
	}
	return base
}

func guildChannelPermissions(guild *discordgo.Guild, channel *discordgo.Channel, member *discordgo.Member, now time.Time) int64 {
	userID := ""
	if member.User != nil {
		userID = member.User.ID
	}
	if userID != "" && guild.OwnerID == userID {
		return permAll
	}
	var base int64
	for _, role := range guild.Roles {
		if role.ID == guild.ID {
			base = role.Permissions
			break
		}
	}
	for _, role := range guild.Roles {
		if slices.Contains(member.Roles, role.ID) {
			base |= role.Permissions
		}
	}
	if base&discordgo.PermissionAdministrator != 0 {
		return permAll
	}
	var remaining []*discordgo.PermissionOverwrite
	for _, overwrite := range channel.PermissionOverwrites {
		if overwrite.ID == guild.ID {
			base = base&^overwrite.Deny | overwrite.Allow
			continue
		}
		remaining = append(remaining, overwrite)
	}
	var denies, allows int64
	for _, overwrite := range remaining {
		if overwrite.Type == discordgo.PermissionOverwriteTypeRole && slices.Contains(member.Roles, overwrite.ID) {
			denies |= overwrite.Deny
			allows |= overwrite.Allow
		}
	}
	base = base&^denies | allows
	for _, overwrite := range remaining {
		if overwrite.Type == discordgo.PermissionOverwriteTypeMember && overwrite.ID == userID {
			base = base&^overwrite.Deny | overwrite.Allow
			break
		}
	}
	if until := member.CommunicationDisabledUntil; until != nil && until.After(now) {
		base &= permTimeoutMask
	}
	return base
}
