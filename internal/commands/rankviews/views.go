package rankviews

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
)

// GotoPageInput is the custom id of the page number text input.
const GotoPageInput string = "goto_page"

// ErrNoPages is returned for a rank list without pages.
var ErrNoPages = errors.New("the rank list needs at least one page")

// RankListView pages through a long rank list with previous, go to page,
// and next buttons. Only the user who ran the command can use it. It is the
// port of rank_views.RankListView.
//
// The bot can run two button callbacks at once, but never a callback during
// the timeout. mu orders the callbacks and the go to page modal, which is not
// part of the view.
type RankListView struct {
	*bot.OwnedView

	mu           sync.Mutex
	pages        []*discordgo.MessageEmbed
	page         int
	original     []*discordgo.MessageEmbed
	originalPage int
	rank, query  string
	players      []ranktracker.Player
	clear        *bot.Button
	before       *bot.Button
	jump         *bot.Button
	after        *bot.Button
}

// updater edits the message a component or modal belongs to.
type updater interface {
	UpdateMessage(ctx context.Context, msg bot.Message) error
}

// modalSubmit is what the go to page modal needs from its interaction.
type modalSubmit interface {
	updater
	Reply(ctx context.Context, msg bot.Message) error
}

// NewRankListView returns a view on the first page. inter is the command
// interaction; its user owns the view.
func NewRankListView(pages []*discordgo.MessageEmbed, inter *bot.Interaction) (*RankListView, error) {
	if len(pages) == 0 {
		return nil, ErrNoPages
	}
	v := &RankListView{pages: pages, original: pages}
	v.before = &bot.Button{
		Style: discordgo.PrimaryButton,
		Emoji: &discordgo.ComponentEmoji{Name: "⬅️"},
		Row:   bot.Row(0),
		Callback: func(ctx context.Context, inter *bot.Interaction) error {
			return v.move(ctx, inter, -1, inter)
		},
	}
	v.jump = &bot.Button{
		Style:    discordgo.SecondaryButton,
		Emoji:    &discordgo.ComponentEmoji{Name: "🔍"},
		Row:      bot.Row(0),
		Callback: v.openGotoPage,
	}
	v.after = &bot.Button{
		Style: discordgo.PrimaryButton,
		Emoji: &discordgo.ComponentEmoji{Name: "➡️"},
		Row:   bot.Row(0),
		Callback: func(ctx context.Context, inter *bot.Interaction) error {
			return v.move(ctx, inter, 1, inter)
		},
	}
	v.clear = &bot.Button{Style: discordgo.SecondaryButton, Label: "Clear search", Row: bot.Row(0),
		Callback: func(ctx context.Context, inter *bot.Interaction) error { return v.clearSearch(ctx, inter, inter) }}
	owned, err := bot.NewOwnedView(inter, v.before, v.jump, v.after, v.clear)
	if err != nil {
		return nil, err
	}
	v.OwnedView = owned
	// The timeout disables the buttons, which a modal submit may be
	// changing at the same moment.
	timeout := owned.View.OnTimeout
	owned.View.OnTimeout = func(ctx context.Context) {
		v.mu.Lock()
		defer v.mu.Unlock()
		timeout(ctx)
	}
	v.updateButtons()
	return v, nil
}

// Page returns the current page index, from 0.
func (v *RankListView) Page() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.page
}

// Embed returns the current page.
func (v *RankListView) Embed() *discordgo.MessageEmbed {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pages[v.page]
}

// Pages returns the number of pages.
func (v *RankListView) Pages() int { v.mu.Lock(); defer v.mu.Unlock(); return len(v.pages) }

// updateButtons turns off the arrows at the ends and numbers the current
// page. The caller holds mu.
func (v *RankListView) updateButtons() {
	v.before.Disabled = v.page == 0
	v.after.Disabled = v.page == len(v.pages)-1
	v.clear.Hidden = v.query == ""
	text := fmt.Sprintf("Page %d/%d", v.page+1, len(v.pages))
	if v.query != "" {
		text += fmt.Sprintf(" • Searching for \"%s\"", v.query)
	}
	v.pages[v.page].Footer = &discordgo.MessageEmbedFooter{Text: text}
}

// message is the edit that shows the current page. The caller holds mu.
func (v *RankListView) message() bot.Message {
	return bot.Message{Embeds: []*discordgo.MessageEmbed{v.pages[v.page]}, View: v.View}
}

// move turns delta pages without leaving the page list and shows the page.
// source, when not nil, becomes the interaction that edits the message on
// timeout.
func (v *RankListView) move(ctx context.Context, u updater, delta int, source *bot.Interaction) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.show(ctx, u, min(max(v.page+delta, 0), len(v.pages)-1), source)
}

func (v *RankListView) clearSearch(ctx context.Context, u updater, source *bot.Interaction) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.query == "" {
		return v.show(ctx, u, v.page, source)
	}
	v.pages, v.query = v.original, ""
	return v.show(ctx, u, v.originalPage, source)
}

// show updates the current view while the caller holds mu.
func (v *RankListView) show(ctx context.Context, u updater, page int, source *bot.Interaction) error {
	v.page = page
	v.updateButtons()
	if err := u.UpdateMessage(ctx, v.message()); err != nil {
		return err
	}
	if source != nil {
		v.SetMessageInteraction(source)
	}
	return nil
}

// GotoPageModal returns the modal that accepts a page number or username.
func (v *RankListView) GotoPageModal() *bot.Modal {
	modal := bot.NewModal("Go to page or search", &discordgo.TextInput{
		CustomID:    GotoPageInput,
		Label:       "Page number or username",
		Style:       discordgo.TextInputShort,
		Placeholder: "Enter a page number or part of a username",
		Required:    true,
		MinLength:   1,
		MaxLength:   16,
	})
	modal.Callback = func(ctx context.Context, inter *bot.Interaction) error {
		return v.gotoPage(ctx, inter, inter.TextValues()[GotoPageInput], inter)
	}
	modal.OnError = func(ctx context.Context, err error, inter *bot.Interaction) {
		bot.ReportCallbackError(ctx, err, inter)
	}
	return modal
}

func (v *RankListView) openGotoPage(ctx context.Context, inter *bot.Interaction) error {
	return inter.SendModal(ctx, v.GotoPageModal())
}

func replyError(ctx context.Context, r modalSubmit, title string, args ...any) error {
	return r.Reply(ctx, bot.Message{
		Embeds:    []*discordgo.MessageEmbed{embeds.MakeError(title, args...)},
		Ephemeral: true,
	})
}

func parsePageNumber(text string) (int64, bool) {
	if strings.Contains(text, "_") {
		return 0, false
	}
	page, err := format.ParsePyInt(text)
	return page, err == nil
}

func filterPlayers(players []ranktracker.Player, query string) []ranktracker.Player {
	lower := strings.ToLower(query)
	var matches []ranktracker.Player
	for _, player := range players {
		if strings.Contains(strings.ToLower(player.Name), lower) {
			matches = append(matches, player)
		}
	}
	return matches
}

// Numeric jumps stay within the current filter. Each new search starts from the full list.
func (v *RankListView) gotoPage(ctx context.Context, r modalSubmit, text string, source *bot.Interaction) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.IsFinished() {
		return replyError(ctx, r, "Expired", "This list has expired. Run the command again.")
	}
	text = strings.TrimSpace(text)
	if page, ok := parsePageNumber(text); ok {
		if page < 1 || page > int64(len(v.pages)) {
			return replyError(ctx, r, "Invalid Page", fmt.Sprintf("Please choose a page between 1 and %d", len(v.pages)))
		}
		return v.show(ctx, r, int(page)-1, source)
	}
	if text == "" {
		return replyError(ctx, r, "Invalid input", "Enter a page number or username.")
	}
	matches := filterPlayers(v.players, text)
	if len(matches) == 0 {
		return replyError(ctx, r, "No matches", "No usernames match your search.")
	}
	if v.query == "" {
		v.originalPage = v.page
	}
	v.pages, v.query = listPages(v.rank, matches, text), text
	return v.show(ctx, r, 0, source)
}
