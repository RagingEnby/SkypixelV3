package auctionhouse

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
)

// twinOwnerTimeout limits all owner name lookups of one alert, so a slow
// player API cannot hold the alert back. The UUID is shown instead.
const twinOwnerTimeout time.Duration = 5 * time.Second

// seymourTwins returns the other Seymour pieces, in any armor slot, with the
// auctioned piece's exact hex. A missing or slow item database must not
// suppress the auction alert, so a failed lookup only logs a warning.
func (t *Tracker) seymourTwins(ctx context.Context, info *auctionInfo) []mongostore.SeymourPiece {
	id, _ := itemText(info.attributes, "uuid")
	if t.twins == nil || id == "" {
		return nil
	}
	pieces, err := t.twins(ctx, id, info.hexCode)
	if err != nil {
		t.logger.Warn("Seymour twin lookup failed", "error", err)
		return nil
	}
	if len(pieces) > 0 {
		t.logger.Info("Found Seymour twins", "item_uuid", id, "hex", info.hexCode, "twins", pieces)
	}
	return pieces
}

// twinPing mentions role, or returns nil when no role is configured.
func twinPing(role int64) *string {
	if role == 0 {
		return nil
	}
	ping := fmt.Sprintf("<@&%d>", role)
	return &ping
}

// twinEmbeds returns one record per twin, as many as fit in the message
// under the auction embed.
func (t *Tracker) twinEmbeds(ctx context.Context, twins []mongostore.SeymourPiece, code string, color int) []*discordgo.MessageEmbed {
	ctx, cancel := context.WithTimeout(ctx, twinOwnerTimeout)
	defer cancel()
	var records []*discordgo.MessageEmbed
	for _, twin := range twins[:min(len(twins), embeds.MaxEmbeds-1)] {
		var lines []string
		if twin.OwnerUUID != "" {
			name, err := t.playerName(ctx, twin.OwnerUUID)
			if err != nil {
				t.logger.Warn(fmt.Sprintf("Cannot find the name of twin owner %s.", twin.OwnerUUID), "error", err)
				name = twin.OwnerUUID
			}
			lines = append(lines, fmt.Sprintf("Last known owner [%s]("+constants.StatsURL+")", format.EscapeMarkdown(name), twin.OwnerUUID))
		}
		if twin.Since > 0 {
			lines = append(lines, "Recorded since "+twinDate(twin.Since))
		}
		if twin.LastSeen > 0 {
			lines = append(lines, "Last seen **"+twinDate(twin.LastSeen)+"**")
		}
		records = append(records, &discordgo.MessageEmbed{
			Type:        discordgo.EmbedTypeRich,
			Title:       "Seymour Twin · " + pyTitle(strings.ReplaceAll(twin.ItemID, "_", " ")),
			Color:       color,
			Description: strings.Join(lines, "\n"),
			Thumbnail: &discordgo.MessageEmbedThumbnail{
				URL: fmt.Sprintf(constants.LeatherImage, constants.SeymourIDs[twin.ItemID], code),
			},
			Footer: &discordgo.MessageEmbedFooter{Text: "Item ID · " + twin.UUID},
		})
	}
	return records
}

func twinDate(milliseconds int64) string {
	return time.UnixMilli(milliseconds).UTC().Format("Jan 2, 2006")
}
