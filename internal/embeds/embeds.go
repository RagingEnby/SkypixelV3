// Package embeds builds and trims Discord embeds and turns them into
// tracker alerts.
//
// Lengths count Unicode code points, as Python's len() does, so text is cut
// at the same places as in the Python bot.
package embeds

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

// Discord's embed limits.
const (
	MaxLength      int = 6000
	MaxEmbeds      int = 10
	MaxFields      int = 25
	MaxTitle       int = 256
	MaxDescription int = 4096
	MaxFieldName   int = 256
	MaxFieldValue  int = 1024
	MaxAuthorName  int = 256
	MaxFooterText  int = 2048
)

// ErrorColor is constants.COLOR_CODES["c"], the red of error embeds.
const ErrorColor int = 0xFF5555

// CurrentBidField names the auction alert field that is edited as bids come
// in.
const CurrentBidField string = "Current Bid"

// CurrentBid returns the text of the Current Bid field: the bid, then the
// bidder's name and the bid's age in small text. A bid of 0 means nobody has
// bid. An empty name or a time of 0 leaves that line out. at is in
// milliseconds.
func CurrentBid(bid int64, bidder string, at int64) string {
	if bid <= 0 {
		return "No bids"
	}
	text := format.Numerize(bid)
	if bidder != "" {
		text += "\n-# by " + format.EscapeMarkdown(bidder)
	}
	if at > 0 {
		text += fmt.Sprintf("\n-# <t:%d:R>", at/1000)
	}
	return text
}

// MakeError returns a red error embed with a credit footer. The arguments
// are joined with newlines into the description.
func MakeError(title string, args ...any) *discordgo.MessageEmbed {
	lines := make([]string, len(args))
	for i, arg := range args {
		lines[i] = fmt.Sprint(arg)
	}
	return Fit(AddFooter(&discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Title:       title,
		Description: strings.Join(lines, "\n"),
		Color:       ErrorColor,
	}))
}

// AddFooter sets a random credit footer with the owner's icon.
func AddFooter(embed *discordgo.MessageEmbed) *discordgo.MessageEmbed {
	footers := constants.CreditFooters
	embed.Footer = &discordgo.MessageEmbedFooter{
		Text:    footers[rand.IntN(len(footers))],
		IconURL: constants.OwnerPFP,
	}
	return embed
}

// Truncate cuts text to limit code points and closes a code block that the
// cut left open.
func Truncate(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	cut := string(runes[:pyIndex(limit, len(runes))])
	if strings.Count(cut, "```")%2 == 0 {
		return cut
	}
	cut = string(runes[:pyIndex(max(0, limit-4), len(runes))])
	if strings.Count(cut, "```")%2 != 0 {
		return cut + "…```"
	}
	return strings.TrimRight(cut, "`")
}

// pyIndex turns a Python slice end into a Go index: negative counts from
// the end.
func pyIndex(end, length int) int {
	if end < 0 {
		end += length
	}
	return min(max(end, 0), length)
}

// prefix returns the first n code points of s.
func prefix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// isPySpace matches Python's str.isspace, which also counts the ASCII
// separators U+001C to U+001F.
func isPySpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

func strippedLen(s string) int {
	return runeLen(strings.TrimFunc(s, isPySpace))
}

// Len returns the embed's length as disnake counts it: the stripped title,
// description, field names and values, footer text, and author name.
func Len(embed *discordgo.MessageEmbed) int {
	if embed == nil {
		return 0
	}
	total := strippedLen(embed.Title) + strippedLen(embed.Description)
	for _, field := range embed.Fields {
		total += strippedLen(field.Name) + strippedLen(field.Value)
	}
	if embed.Footer != nil {
		total += strippedLen(embed.Footer.Text)
	}
	if embed.Author != nil {
		total += strippedLen(embed.Author.Name)
	}
	return total
}

// TotalLen returns the summed length of embeds.
func TotalLen(embeds []*discordgo.MessageEmbed) int {
	total := 0
	for _, embed := range embeds {
		total += Len(embed)
	}
	return total
}

// Fit trims the embed in place to Discord's limits and MaxLength.
func Fit(embed *discordgo.MessageEmbed) *discordgo.MessageEmbed {
	return FitTo(embed, MaxLength)
}

// FitTo trims the embed in place to Discord's limits and maxLength. It cuts
// the last fields first, then the description, footer, author, and title.
func FitTo(embed *discordgo.MessageEmbed, maxLength int) *discordgo.MessageEmbed {
	if embed.Title != "" {
		embed.Title = prefix(embed.Title, MaxTitle)
	}
	if embed.Description != "" {
		embed.Description = Truncate(embed.Description, MaxDescription)
	}
	if len(embed.Fields) > MaxFields {
		embed.Fields = embed.Fields[:MaxFields]
	}
	for i, field := range embed.Fields {
		embed.Fields[i] = &discordgo.MessageEmbedField{
			Name:   prefix(field.Name, MaxFieldName),
			Value:  Truncate(field.Value, MaxFieldValue),
			Inline: field.Inline,
		}
	}
	if embed.Author != nil && embed.Author.Name != "" {
		embed.Author.Name = prefix(embed.Author.Name, MaxAuthorName)
	}
	if embed.Footer != nil && embed.Footer.Text != "" {
		embed.Footer.Text = prefix(embed.Footer.Text, MaxFooterText)
	}
	for i := len(embed.Fields) - 1; i >= 0; i-- {
		excess := Len(embed) - maxLength
		if excess <= 0 {
			break
		}
		field := embed.Fields[i]
		valueLen := runeLen(field.Value)
		// Cutting a code block can leave nothing, and Discord rejects an
		// empty field value, so drop the field then.
		cut := ""
		if valueLen > excess {
			cut = Truncate(field.Value, valueLen-excess)
		}
		if cut != "" {
			embed.Fields[i] = &discordgo.MessageEmbedField{Name: field.Name, Value: cut, Inline: field.Inline}
		} else {
			embed.Fields = append(embed.Fields[:i], embed.Fields[i+1:]...)
		}
	}
	if excess := Len(embed) - maxLength; excess > 0 && embed.Description != "" {
		embed.Description = Truncate(embed.Description, max(0, runeLen(embed.Description)-excess))
	}
	if excess := Len(embed) - maxLength; excess > 0 && embed.Footer != nil && embed.Footer.Text != "" {
		text := prefix(embed.Footer.Text, max(0, runeLen(embed.Footer.Text)-excess))
		if text != "" {
			embed.Footer.Text = text
		} else {
			embed.Footer = nil
		}
	}
	if excess := Len(embed) - maxLength; excess > 0 && embed.Author != nil && embed.Author.Name != "" {
		name := prefix(embed.Author.Name, max(0, runeLen(embed.Author.Name)-excess))
		if name != "" {
			embed.Author.Name = name
		} else {
			embed.Author = nil
		}
	}
	if excess := Len(embed) - maxLength; excess > 0 && embed.Title != "" {
		embed.Title = prefix(embed.Title, max(0, runeLen(embed.Title)-excess))
	}
	return embed
}

// FitAll returns trimmed copies of the first ten embeds whose combined
// length fits in one message. The originals are not changed, so cached
// embeds keep their full text.
func FitAll(embeds []*discordgo.MessageEmbed) []*discordgo.MessageEmbed {
	count := min(len(embeds), MaxEmbeds)
	copies := make([]*discordgo.MessageEmbed, count)
	for i, embed := range embeds[:count] {
		copies[i] = Fit(Clone(embed))
	}
	total := TotalLen(copies)
	if total > MaxLength {
		for _, embed := range copies {
			budget := 1 + (MaxLength-len(copies))*Len(embed)/total
			FitTo(embed, budget)
		}
	}
	return copies
}

// Clone returns a deep copy of the embed.
func Clone(embed *discordgo.MessageEmbed) *discordgo.MessageEmbed {
	if embed == nil {
		return &discordgo.MessageEmbed{}
	}
	clone := *embed
	if embed.Footer != nil {
		footer := *embed.Footer
		clone.Footer = &footer
	}
	if embed.Image != nil {
		image := *embed.Image
		clone.Image = &image
	}
	if embed.Thumbnail != nil {
		thumbnail := *embed.Thumbnail
		clone.Thumbnail = &thumbnail
	}
	if embed.Video != nil {
		video := *embed.Video
		clone.Video = &video
	}
	if embed.Provider != nil {
		provider := *embed.Provider
		clone.Provider = &provider
	}
	if embed.Author != nil {
		author := *embed.Author
		clone.Author = &author
	}
	if embed.Fields != nil {
		clone.Fields = make([]*discordgo.MessageEmbedField, len(embed.Fields))
		for i, field := range embed.Fields {
			copied := *field
			clone.Fields[i] = &copied
		}
	}
	return &clone
}

// MakeAlert returns an alert for a tracker to save with its state. The
// embeds are trimmed copies; threadID 0 means no thread.
func MakeAlert(channelID int64, content *string, threadID int64, embeds ...*discordgo.MessageEmbed) store.Alert {
	return store.Alert{
		ChannelID: channelID,
		ThreadID:  threadID,
		Content:   content,
		Embeds:    FitAll(embeds),
	}
}

// Broadcast returns the alerts that send one embed to each channel with its
// ping. A nil embed sends only the ping.
func Broadcast(channels subscriptions.Channels, embed *discordgo.MessageEmbed, ping bool) []store.Alert {
	batch := []*discordgo.MessageEmbed{}
	if embed != nil {
		batch = append(batch, embed)
	}
	return broadcastBatches(channels, [][]*discordgo.MessageEmbed{batch}, ping)
}

// BroadcastAll returns the alerts that send the embeds to each channel. A
// long list is split into messages of at most ten embeds and MaxLength
// characters, and only the first message pings, so a split broadcast pings
// once. Each embed is trimmed in place first. An empty list sends nothing.
func BroadcastAll(channels subscriptions.Channels, embeds []*discordgo.MessageEmbed, ping bool) []store.Alert {
	var batches [][]*discordgo.MessageEmbed
	var batch []*discordgo.MessageEmbed
	length := 0
	for _, candidate := range embeds {
		Fit(candidate)
		size := Len(candidate)
		if len(batch) > 0 && (len(batch) == MaxEmbeds || length+size > MaxLength) {
			batches = append(batches, batch)
			batch, length = nil, 0
		}
		batch = append(batch, candidate)
		length += size
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return broadcastBatches(channels, batches, ping)
}

func broadcastBatches(channels subscriptions.Channels, batches [][]*discordgo.MessageEmbed, ping bool) []store.Alert {
	alerts := make([]store.Alert, 0, len(batches)*len(channels))
	for index, batch := range batches {
		for _, channel := range channels {
			content := ""
			if ping && index == 0 {
				content = channel.Ping
			}
			alerts = append(alerts, MakeAlert(channel.ID, &content, 0, batch...))
		}
	}
	return alerts
}
