package ranktracker

import (
	"fmt"
	"slices"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

// specialKey is the subscription list for ranks without their own list.
const specialKey string = "special"

// RankColor returns the embed color of a rank.
func RankColor(rank string) int {
	if color, ok := constants.RankColors[rank]; ok {
		return color
	}
	return constants.DefaultEmbedColor
}

// MakeEmbed returns a rank alert embed: the title, the rank's color, a credit
// footer, and the player's tag and head as the author.
func MakeEmbed(uuid, name, rank, title string) *discordgo.MessageEmbed {
	embed := embeds.AddFooter(&discordgo.MessageEmbed{
		Type:  discordgo.EmbedTypeRich,
		Title: title,
		Color: RankColor(rank),
	})
	embed.Author = &discordgo.MessageEmbedAuthor{
		Name:    FormatRank(rank) + " " + name,
		IconURL: fmt.Sprintf(constants.MCHeadImage, uuid),
	}
	return embed
}

// rankChannels returns the channels that follow a rank: its own list, or
// the special list for a rank without one.
func (t *Tracker) rankChannels(rank string) subscriptions.Channels {
	if channels, ok := t.subscriptions.Rank.Get(rank); ok {
		return channels
	}
	channels, _ := t.subscriptions.Rank.Get(specialKey)
	return channels
}

func (t *Tracker) send(rank string, embed *discordgo.MessageEmbed, ping bool) []store.Alert {
	return embeds.Broadcast(t.rankChannels(rank), embed, ping)
}

func (t *Tracker) logAlert(embed *discordgo.MessageEmbed) {
	t.logger.Info("rank tracker alert: " + embed.Title)
}

// onRankAdd announces a player who gained a special rank.
func (t *Tracker) onRankAdd(uuid, name, rank string) []store.Alert {
	embed := MakeEmbed(uuid, name, rank,
		format.EscapeMarkdown(name)+" now has "+FormatRank(rank)+" rank!")
	t.logAlert(embed)
	return t.send(rank, embed, true)
}

// onRankChange sends one alert to every channel that follows the old or the
// new rank.
func (t *Tracker) onRankChange(uuid, name, before, after string) []store.Alert {
	embed := MakeEmbed(uuid, name, after,
		format.EscapeMarkdown(name)+" went from "+FormatRank(before)+" to "+FormatRank(after)+" rank!")
	t.logAlert(embed)
	channels := t.rankChannels(before).Merge(t.rankChannels(after))
	return embeds.Broadcast(channels, embed, true)
}

// onRankRemove announces a player who lost a special rank.
func (t *Tracker) onRankRemove(uuid, name, rank string) []store.Alert {
	embed := MakeEmbed(uuid, name, rank,
		format.EscapeMarkdown(name)+" has lost "+FormatRank(rank)+" rank")
	t.logAlert(embed)
	return t.send(rank, embed, true)
}

// onNameChange announces a special rank player's new name without a ping.
func (t *Tracker) onNameChange(uuid, before, after, rank string) []store.Alert {
	embed := MakeEmbed(uuid, after, rank,
		format.EscapeMarkdown(before)+" changed their IGN to "+format.EscapeMarkdown(after))
	t.logAlert(embed)
	return t.send(rank, embed, false)
}

// ShrunkenRanks returns the ranks with at least five players that lost more
// than half of them, sorted.
func ShrunkenRanks(before, after *store.Map[PlayerRank]) []string {
	oldCounts := map[string]int{}
	for _, player := range before.All() {
		oldCounts[player.Rank]++
	}
	newCounts := map[string]int{}
	for _, player := range after.All() {
		newCounts[player.Rank]++
	}
	var shrunken []string
	for rank, count := range oldCounts {
		// newCounts[rank] < count / 2, without the float.
		if count >= 5 && 2*newCounts[rank] < count {
			shrunken = append(shrunken, rank)
		}
	}
	slices.Sort(shrunken)
	return shrunken
}

// rankChange is a saved player whose rank changed or who lost their rank.
// New is "" with Present false for a lost rank.
type rankChange struct {
	UUID    string
	Old     string
	New     string
	Present bool
}

// rankChanges returns the saved players whose rank is different in after.
func rankChanges(before, after *store.Map[PlayerRank]) map[rankChange]struct{} {
	changes := map[rankChange]struct{}{}
	for uuid, old := range before.All() {
		current, ok := after.Get(uuid)
		if ok && current.Rank == old.Rank {
			continue
		}
		changes[rankChange{UUID: uuid, Old: old.Rank, New: current.Rank, Present: ok}] = struct{}{}
	}
	return changes
}

// sameRanks compares two rank maps as Python dicts compare: same keys and
// values, in any order.
func sameRanks(a, b *store.Map[PlayerRank]) bool {
	if a.Len() != b.Len() {
		return false
	}
	for uuid, player := range a.All() {
		other, ok := b.Get(uuid)
		if !ok || other != player {
			return false
		}
	}
	return true
}
