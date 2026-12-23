// Package rankviews is the /ranks command and its paged rank list. It is the
// Go port of skypixel/commands/rank_views.py and of the slash commands in
// skypixel/trackers/ranktracker.py. The commands live here because they need
// internal/bot, which tracker packages must not import; they reach the rank
// helpers through *ranktracker.Ranks.
package rankviews

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
)

// PageLength is the description length after which a rank list starts a new
// page. A page can run one name past it.
const PageLength int = 1000

// Deps is what /ranks needs.
type Deps struct {
	Ranks *ranktracker.Ranks
}

// Cog holds the /ranks handlers.
type Cog struct {
	ranks *ranktracker.Ranks
}

// New returns the handlers.
func New(deps Deps) *Cog {
	return &Cog{ranks: deps.Ranks}
}

// Register adds /ranks to the bot.
func Register(b *bot.Bot, ranks *ranktracker.Ranks) error {
	if ranks == nil {
		return errors.New("/ranks needs the rank helpers")
	}
	return b.AddCommand(New(Deps{Ranks: ranks}).Command())
}

// commandInteraction is what the handlers need from an interaction.
// *bot.Interaction implements it.
type commandInteraction interface {
	delivery.Responder
	Send(ctx context.Context, msg bot.Message) error
}

func stringOption(inter *bot.Interaction, name string) string {
	if option, ok := inter.Options()[name]; ok && option.Type == discordgo.ApplicationCommandOptionString {
		return option.StringValue()
	}
	return ""
}

// Command returns /ranks with its handlers. The parent handler defers, so
// every subcommand answers with a followup, as in Python.
func (c *Cog) Command() *bot.Command {
	return &bot.Command{
		Definition: Definition(),
		Handler: func(ctx context.Context, inter *bot.Interaction) error {
			return inter.Defer(ctx, bot.DeferOptions{})
		},
		Subcommands: map[string]bot.HandlerFunc{
			"update": func(ctx context.Context, inter *bot.Interaction) error {
				return c.Update(ctx, inter, stringOption(inter, "player"))
			},
			"counts": func(ctx context.Context, inter *bot.Interaction) error {
				return c.Counts(ctx, inter)
			},
			"list": func(ctx context.Context, inter *bot.Interaction) error {
				return c.List(ctx, inter, inter, stringOption(inter, "rank"), stringOption(inter, "query"))
			},
		},
	}
}

func send(ctx context.Context, inter commandInteraction, embed *discordgo.MessageEmbed) error {
	return inter.Send(ctx, bot.Message{Embeds: []*discordgo.MessageEmbed{embed}})
}

func infoEmbed(title, description string) *discordgo.MessageEmbed {
	return embeds.AddFooter(&discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Title:       title,
		Description: description,
		Color:       constants.DefaultEmbedColor,
	})
}

// Update looks up a player's rank so the next rank list read is fresh.
func (c *Cog) Update(ctx context.Context, inter commandInteraction, player string) error {
	rankname, err := c.ranks.Rankname(ctx, player)
	if err != nil {
		if !mojang.IsNotFound(err) {
			return err
		}
		if !mojang.IsValidIdentifier(player) {
			return delivery.SendError(ctx, inter, "Invalid player!", "Enter a Minecraft username or UUID.")
		}
		return delivery.SendError(ctx, inter, "Player not found!",
			fmt.Sprintf("No player named [%s](https://namemc.com/search?q=%s) was found. Please check your spelling and try again.",
				player, strings.ToLower(player)))
	}
	c.ranks.Invalidate()
	embed := embeds.AddFooter(&discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Description: fmt.Sprintf("Successfully updated `%s`", format.RemoveColorCodes(rankname)),
		Color:       constants.ColorCodes["a"],
	})
	embed.Image = &discordgo.MessageEmbedImage{URL: catalog.ToMCText(rankname)}
	return send(ctx, inter, embed)
}

// Counts shows each special rank's player count, largest first.
func (c *Cog) Counts(ctx context.Context, inter commandInteraction) error {
	counts, err := c.ranks.RankCountList(ctx)
	if err != nil {
		return err
	}
	lines := make([]string, 0, len(counts))
	for _, count := range counts {
		if count.Rank == "normal" {
			continue
		}
		lines = append(lines, fmt.Sprintf("**%s:** `%s`", ranktracker.FormatRank(count.Rank), format.Commaize(count.Count)))
	}
	return send(ctx, inter, infoEmbed("Rank Counts", strings.Join(lines, "\n")))
}

// List shows the players of one rank, sorted by name. A list with multiple
// players gets a RankListView owned by owner, the command interaction. An
// optional query jumps to a page number or filters usernames on load.
func (c *Cog) List(ctx context.Context, inter commandInteraction, owner *bot.Interaction, rank, query string) error {
	players, err := c.ranks.RankList(ctx, rank)
	if err != nil {
		return err
	}
	pages := ListPages(rank, players)
	query = strings.TrimSpace(query)
	startPage := 0
	var filtered []*discordgo.MessageEmbed
	if query != "" {
		if page, ok := parsePageNumber(query); ok {
			if page < 1 || page > int64(len(pages)) {
				return delivery.SendError(ctx, inter, "Invalid Page", fmt.Sprintf("Please choose a page between 1 and %d", len(pages)))
			}
			startPage = int(page) - 1
			query = ""
		} else {
			matches := filterPlayers(players, query)
			if len(matches) == 0 {
				return delivery.SendError(ctx, inter, "No matches", "No usernames match your search.")
			}
			filtered = listPages(rank, matches, query)
		}
	}
	if len(players) < 2 {
		embed := pages[0]
		if filtered != nil {
			embed = filtered[0]
			embed.Footer = &discordgo.MessageEmbedFooter{Text: fmt.Sprintf(`Page 1/1 • Searching for "%s"`, query)}
		} else {
			embed = embeds.AddFooter(embed)
		}
		return send(ctx, inter, embed)
	}
	view, err := NewRankListView(pages, owner)
	if err != nil {
		return err
	}
	view.rank, view.players = rank, players
	if filtered != nil {
		view.pages, view.query = filtered, query
	} else {
		view.page = startPage
	}
	view.updateButtons()
	return inter.Send(ctx, bot.Message{Embeds: []*discordgo.MessageEmbed{view.Embed()}, View: view.View})
}

// ListPages splits a rank list into embeds. Names are sorted without case
// and joined with commas; a page takes names until its description reaches
// PageLength characters.
func ListPages(rank string, players []ranktracker.Player) []*discordgo.MessageEmbed {
	return listPages(rank, players, "")
}

func listPages(rank string, players []ranktracker.Player, query string) []*discordgo.MessageEmbed {
	var pattern *regexp.Regexp
	if query != "" {
		pattern = regexp.MustCompile("(?i)" + regexp.QuoteMeta(query))
	}
	type keyed struct {
		key  string
		name string
	}
	sorted := make([]keyed, len(players))
	for i, player := range players {
		sorted[i] = keyed{key: strings.ToLower(player.Name), name: player.Name}
	}
	slices.SortStableFunc(sorted, func(a, b keyed) int { return strings.Compare(a.key, b.key) })
	title := fmt.Sprintf("%s Ranks! (%d)", ranktracker.FormatRank(rank), len(sorted))
	color := ranktracker.RankColor(rank)
	newPage := func() *discordgo.MessageEmbed {
		return &discordgo.MessageEmbed{Type: discordgo.EmbedTypeRich, Title: title, Color: color}
	}
	pages := []*discordgo.MessageEmbed{newPage()}
	var description strings.Builder
	length := 0
	for i, player := range sorted {
		if length >= PageLength {
			pages[len(pages)-1].Description = description.String()
			pages = append(pages, newPage())
			description.Reset()
			length = 0
		}
		piece := highlightName(player.name, pattern)
		switch {
		case i == len(sorted)-1 && len(sorted) >= 2:
			piece = "and " + piece
		case i == 0 && len(sorted) == 2:
			piece += " "
		case i < len(sorted)-1:
			piece += ", "
		}
		description.WriteString(piece)
		length += utf8.RuneCountInString(piece)
	}
	pages[len(pages)-1].Description = description.String()
	return pages
}

// highlightName escapes Discord markdown in name and bolds every matched span,
// merging adjacent matches so Discord never sees touching bold delimiters.
func highlightName(name string, pattern *regexp.Regexp) string {
	if pattern == nil {
		return format.EscapeMarkdown(name)
	}
	spans := pattern.FindAllStringIndex(name, -1)
	if len(spans) == 0 {
		return format.EscapeMarkdown(name)
	}
	merged := spans[:0]
	for _, span := range spans {
		if len(merged) > 0 && merged[len(merged)-1][1] == span[0] {
			merged[len(merged)-1][1] = span[1]
			continue
		}
		merged = append(merged, span)
	}
	var out strings.Builder
	pos := 0
	for _, span := range merged {
		if span[0] > pos {
			out.WriteString(format.EscapeMarkdown(name[pos:span[0]]))
		}
		out.WriteString("**")
		out.WriteString(format.EscapeMarkdown(name[span[0]:span[1]]))
		out.WriteString("**")
		pos = span[1]
	}
	if pos < len(name) {
		out.WriteString(format.EscapeMarkdown(name[pos:]))
	}
	return out.String()
}
