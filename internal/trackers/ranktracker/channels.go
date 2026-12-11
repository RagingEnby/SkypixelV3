package ranktracker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

// renameConcurrency limits the channel renames in flight. Each channel has
// its own rate limit, so renames of different channels can run at once.
const renameConcurrency int = 8

// Channels is the part of the Discord client that renames the rank stat
// channels. SessionChannels implements it on a discordgo session.
type Channels interface {
	// Channel returns a copy of a cached channel or thread, or nil when it
	// is not cached.
	Channel(id int64) *discordgo.Channel
	// RenameChannel renames a channel.
	RenameChannel(ctx context.Context, id int64, name string) error
}

// SessionChannels implements Channels with a discordgo session.
type SessionChannels struct {
	Session *discordgo.Session
}

// Channel returns a copy of the cached channel, taken under the state lock,
// because discordgo updates cached channels in place.
func (s SessionChannels) Channel(id int64) *discordgo.Channel {
	if s.Session == nil || s.Session.State == nil {
		return nil
	}
	state := s.Session.State
	channel, err := state.Channel(strconv.FormatInt(id, 10))
	if err != nil {
		return nil
	}
	state.RLock()
	defer state.RUnlock()
	copied := *channel
	return &copied
}

// RenameChannel renames the channel over REST.
func (s SessionChannels) RenameChannel(ctx context.Context, id int64, name string) error {
	_, err := s.Session.ChannelEdit(strconv.FormatInt(id, 10), &discordgo.ChannelEdit{Name: name}, discordgo.WithContext(ctx))
	return err
}

// updateStatChannels counts the players of each rank and renames the stat
// channels to match.
func (t *Tracker) updateStatChannels(ctx context.Context, playerRanks *store.Map[PlayerRank]) error {
	counts := store.NewMap[int](0)
	for _, player := range playerRanks.All() {
		count, _ := counts.Get(player.Rank)
		counts.Set(player.Rank, count+1)
	}
	return t.editStatChannels(ctx, counts)
}

type rename struct {
	channelID int64
	name      string
}

// editStatChannels renames each subscribed rank channel whose name starts
// with "<rank>-" to "<rank>-<count>". The special channels count every rank
// without its own list. A failed rename is logged, not returned.
func (t *Tracker) editStatChannels(ctx context.Context, counts *store.Map[int]) error {
	if t.channels == nil {
		return nil
	}
	ranks := t.subscriptions.Rank
	special := 0
	for rank, count := range counts.All() {
		if !ranks.Has(rank) {
			special += count
		}
	}
	var renames []rename
	for _, section := range ranks {
		count, _ := counts.Get(section.Key)
		if section.Key == specialKey {
			count = special
		}
		name := section.Key + "-" + strconv.Itoa(count)
		for _, subscribed := range section.Channels {
			channel := t.channels.Channel(subscribed.ID)
			// Rank lists may hold threads, and an archived thread is not
			// cached. Only text channels can be stat channels, so skip the
			// rest quietly instead of logging an error on every poll.
			if channel == nil || !subscriptions.IsTextChannel(channel) {
				continue
			}
			if strings.HasPrefix(channel.Name, section.Key+"-") && channel.Name != name {
				t.logger.Info(fmt.Sprintf("renaming #%s (%s) to %s", channel.Name, channel.ID, name))
				renames = append(renames, rename{channelID: subscribed.ID, name: name})
			}
		}
	}
	if len(renames) == 0 {
		return nil
	}
	slots := make(chan struct{}, renameConcurrency)
	var wg sync.WaitGroup
	for _, job := range renames {
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			// A panic in the rename is logged like a failed rename, even
			// after ctx ends, so it is never hidden as a cancellation.
			err := safego.Call(func() error { return t.channels.RenameChannel(ctx, job.channelID, job.name) })
			var panicked *safego.PanicError
			if err != nil && (ctx.Err() == nil || errors.As(err, &panicked)) {
				t.logger.Error("Cannot rename a rank channel.", "error", err)
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}
