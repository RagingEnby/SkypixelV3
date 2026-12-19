// Package rankviews is the /ranks command and its paged rank list. It is the
// Go port of skypixel/commands/rank_views.py and of the slash commands in
// skypixel/trackers/ranktracker.py. The commands live here because they need
// internal/bot, which tracker packages must not import; they reach the
// tracker's state and rank helpers through *ranktracker.Tracker.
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
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
)

// PageLength is the description length after which a rank list starts a new
// page. A page can run one name past it.
const PageLength int = 1000

// Players looks up one player by name or UUID. *mojang.Client implements it.
type Players interface {
	Get(ctx context.Context, identifier string) (*mojang.Player, error)
}

// Deps is what /ranks needs.
type Deps struct {
	Tracker *ranktracker.Tracker
	Players Players
	// IsOwner reports whether a user owns the bot. Nil means bot.IsOwner.
	IsOwner func(userID int64) bool
}

// Cog holds the /ranks handlers.
type Cog struct {
	tracker *ranktracker.Tracker
	ranks   *ranktracker.Ranks
	players Players
	isOwner func(userID int64) bool
	// watchLimit is ranktracker.WatchListLimit. Tests lower it, as the
	// Python tests patched WATCH_LIST_LIMIT.
	watchLimit int
}

// New returns the handlers.
func New(deps Deps) *Cog {
	isOwner := deps.IsOwner
	if isOwner == nil {
		isOwner = bot.IsOwner
	}
	return &Cog{
		tracker:    deps.Tracker,
		ranks:      deps.Tracker.Ranks(),
		players:    deps.Players,
		isOwner:    isOwner,
		watchLimit: ranktracker.WatchListLimit,
	}
}

// Register adds /ranks to the bot. tracker is the rank tracker the bot
// polls, so the command and the tracker share one watchlist.
func Register(b *bot.Bot, tracker *ranktracker.Tracker) error {
	if tracker == nil {
		return errors.New("/ranks needs the rank tracker")
	}
	return b.AddCommand(New(Deps{Tracker: tracker, Players: b.Services.Mojang}).Command())
}

// commandInteraction is what the handlers need from an interaction.
// *bot.Interaction implements it.
type commandInteraction interface {
	delivery.Responder
	Send(ctx context.Context, msg bot.Message) error
	UserID() int64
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
			"watch": func(ctx context.Context, inter *bot.Interaction) error {
				return c.Watch(ctx, inter, stringOption(inter, "player"))
			},
			"unwatch": func(ctx context.Context, inter *bot.Interaction) error {
				return c.Unwatch(ctx, inter, stringOption(inter, "player"))
			},
			"watchlist": func(ctx context.Context, inter *bot.Interaction) error {
				return c.ShowWatchlist(ctx, inter)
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

// lookup finds the player for watch and unwatch. It returns nil after it
// told the user that the player does not exist.
func (c *Cog) lookup(ctx context.Context, inter commandInteraction, player string) (*mojang.Player, error) {
	found, err := c.players.Get(ctx, player)
	if err == nil {
		return found, nil
	}
	if !mojang.IsNotFound(err) {
		return nil, err
	}
	return nil, delivery.SendError(ctx, inter, "Player not found!",
		fmt.Sprintf("I couldn't find the player `%s`!", strings.ReplaceAll(player, "`", "")))
}

func (c *Cog) alreadyWatching(ctx context.Context, inter commandInteraction, player *mojang.Player) error {
	return delivery.SendError(ctx, inter, "Already Watching!",
		fmt.Sprintf("`%s` is already in the watchlist.", player.Name))
}

// Watch adds a player to the watchlist, which the tracker checks every poll.
func (c *Cog) Watch(ctx context.Context, inter commandInteraction, name string) error {
	player, err := c.lookup(ctx, inter, name)
	if player == nil {
		return err
	}
	watchList := c.tracker.WatchList()
	if watchList.Has(player.ID) {
		return c.alreadyWatching(ctx, inter, player)
	}
	// The limit and presence are checked under the save lock, so two watch
	// commands at once cannot both take the last slot or overwrite each
	// other's entry.
	added, err := watchList.SetAndSave(ctx, player.ID, ranktracker.NewWatchEntry(player.Name, inter.UserID()),
		store.SetOptions[ranktracker.WatchEntry]{
			Expected: store.Missing[ranktracker.WatchEntry](),
			MaxSize:  c.watchLimit,
		})
	if err != nil {
		return err
	}
	if !added && watchList.Has(player.ID) {
		return c.alreadyWatching(ctx, inter, player)
	}
	if !added {
		return delivery.SendError(ctx, inter, "Watchlist Full!",
			fmt.Sprintf("The watchlist can hold %d players. Wait for a watched player's rank to change, or remove one with /ranks unwatch.",
				c.watchLimit))
	}
	return send(ctx, inter, infoEmbed("Added To Watchlist",
		fmt.Sprintf("Now tracking `%s` for rank changes!", player.Name)))
}

// Unwatch removes a player. Only the user who added them, or the bot owner,
// may.
func (c *Cog) Unwatch(ctx context.Context, inter commandInteraction, name string) error {
	player, err := c.lookup(ctx, inter, name)
	if player == nil {
		return err
	}
	watchList := c.tracker.WatchList()
	entry, ok := watchList.Get(player.ID)
	if !ok {
		return delivery.SendError(ctx, inter, "Not Watching!",
			fmt.Sprintf("`%s` is not in the watchlist.", player.Name))
	}
	if !entry.AddedByUser(inter.UserID()) && !c.isOwner(inter.UserID()) {
		return delivery.SendError(ctx, inter, "Not Your Player!",
			"Only the user who added this player can remove them.")
	}
	removed, err := watchList.RemoveAndSave(ctx, player.ID, store.Holding(entry))
	if err != nil {
		return err
	}
	if !removed {
		return delivery.SendError(ctx, inter, "Watchlist Changed!", "This entry changed while you were removing it. Check /ranks watchlist and try again.")
	}
	return send(ctx, inter, infoEmbed("Removed From Watchlist",
		fmt.Sprintf("No longer tracking `%s`.", player.Name)))
}

// ShowWatchlist lists the watched players and who added them.
func (c *Cog) ShowWatchlist(ctx context.Context, inter commandInteraction) error {
	var lines []string
	for uuid, entry := range c.tracker.WatchList().Data().All() {
		if entry.Legacy {
			lines = append(lines, "`"+uuid+"`")
			continue
		}
		lines = append(lines, fmt.Sprintf("`%s` added by <@%s>", entry.NameOr(uuid), entry.AddedByText()))
	}
	description := strings.Join(lines, "\n")
	if description == "" {
		description = "Nobody is being watched."
	}
	return send(ctx, inter, infoEmbed(fmt.Sprintf("Watchlist (%d/%d)", len(lines), c.watchLimit), description))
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
