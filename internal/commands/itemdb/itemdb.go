// Package itemdb is the port of skypixel/commands/itemdb.py and
// skypixel/commands/item_views.py: the /itemdb slash command and its
// subcommands, the memento autocomplete, the item embed and its buttons, the
// "View Lore" button, and the soul search pages.
package itemdb

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/items"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// LoggerName is the Python logger name of commands/itemdb.py.
const LoggerName string = "skypixel.commands.itemdb"

// ItemDB is the item database. *mongostore.ItemRepository implements it.
type ItemDB interface {
	SoulFinder
	Search(ctx context.Context, query, projection any, limit int) ([]types.Document, error)
	CacheItems(items []types.Document)
	GetItem(ctx context.Context, uuid string) (types.Document, error)
	SearchSouls(ctx context.Context, query any) ([]mongostore.SoulRank, error)
	FindOne(ctx context.Context, filter any) (types.Document, error)
}

// Deps is what the item database commands use.
type Deps struct {
	Items   ItemDB
	Players Players
	Catalog *catalog.Catalog
	// Logger is the bot's root logger. The cog names its own loggers.
	Logger *slog.Logger
	// IsOwner reports whether a user owns the bot. Nil uses bot.IsOwner.
	IsOwner func(userID int64) bool
}

// Cog holds the item database commands. It is the port of ItemDBCog.
type Cog struct {
	items    ItemDB
	catalog  *catalog.Catalog
	renderer *Renderer
	logger   *slog.Logger
	isOwner  func(userID int64) bool
	// viewMade sees each soul search view. Tests set it.
	viewMade func(view *SoulSearchView)
}

// New returns the cog.
func New(deps Deps) *Cog {
	root := deps.Logger
	if root == nil {
		root = slog.Default()
	}
	isOwner := deps.IsOwner
	if isOwner == nil {
		isOwner = bot.IsOwner
	}
	return &Cog{
		items:   deps.Items,
		catalog: deps.Catalog,
		renderer: &Renderer{
			Players: deps.Players,
			Catalog: deps.Catalog,
			Logger:  logging.Named(root, ViewsLoggerName),
		},
		logger:  logging.Named(root, LoggerName),
		isOwner: isOwner,
	}
}

// Register adds /itemdb and the "View Lore" button hook to the bot. Call it
// after the catalog is loaded.
func Register(b *bot.Bot) error {
	cog := New(Deps{
		Items:   b.Services.Items,
		Players: b.Services.Mojang,
		Catalog: b.Services.Catalog,
		Logger:  b.Root(),
	})
	if err := b.AddCommand(cog.Command()); err != nil {
		return err
	}
	b.OnButtonClick(cog.OnButtonClick)
	return nil
}

// Renderer returns the item embed builder.
func (c *Cog) Renderer() *Renderer { return c.renderer }

// commandInteraction is what the command handlers need from an interaction.
// *bot.Interaction implements it.
type commandInteraction interface {
	delivery.Responder
	Send(ctx context.Context, msg bot.Message) error
	UserID() int64
}

// buttonInteraction is what the lore button needs from an interaction.
type buttonInteraction interface {
	Defer(ctx context.Context, opts bot.DeferOptions) error
	Send(ctx context.Context, msg bot.Message) error
}

// Command returns /itemdb with its handlers.
func (c *Cog) Command() *bot.Command {
	return &bot.Command{
		Definition: Definition(),
		Handler: func(ctx context.Context, inter *bot.Interaction) error {
			return inter.Defer(ctx, bot.DeferOptions{})
		},
		Subcommands: map[string]bot.HandlerFunc{
			"search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.Search(ctx, inter, stringOption(inter.Options(), "query"))
			},
			"soul-search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.SoulSearch(ctx, inter, soulSearchOptions(inter.Options()))
			},
			"clay-search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.ClaySearch(ctx, inter, giftSearchOptions(inter.Options()))
			},
			"basket-search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.BasketSearch(ctx, inter, basketSearchOptions(inter.Options()))
			},
			"elevator-search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.ElevatorSearch(ctx, inter, giftSearchOptions(inter.Options()))
			},
			"memento-search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.MementoSearch(ctx, inter, mementoSearchOptions(inter.Options()))
			},
			"racinghelm-search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.RacingHelmSearch(ctx, inter, racingHelmSearchOptions(inter.Options()))
			},
			"spacehelm-search": func(ctx context.Context, inter *bot.Interaction) error {
				return c.SpaceHelmSearch(ctx, inter, giftSearchOptions(inter.Options()))
			},
		},
		Autocomplete: map[string]bot.AutocompleteFunc{
			"memento-search memento": func(_ context.Context, _ *bot.Interaction, value string) ([]*discordgo.ApplicationCommandOptionChoice, error) {
				return c.MementoChoices(value), nil
			},
		},
	}
}

// Options of the search subcommands. An empty string or a nil number is an
// option the user left out, as None is in Python.

// SoulSearchOptions are the options of /itemdb soul-search.
type SoulSearchOptions struct {
	CapturedRank   types.PrefixRank
	CapturedPlayer string
	CapturedByRank types.PrefixRank
	CapturedByName string
	CakeOwnerRank  types.PrefixRank
	CakeOwnerName  string
}

// GiftSearchOptions are the options of the clay, elevator, and space helmet
// searches.
type GiftSearchOptions struct {
	Edition       *int64
	SenderRank    types.PrefixRank
	SenderName    string
	RecipientRank types.PrefixRank
	RecipientName string
}

// BasketSearchOptions are the options of /itemdb basket-search.
type BasketSearchOptions struct {
	Edition          *int64
	BasketPlayerRank types.PrefixRank
	BasketPlayerName string
}

// MementoSearchOptions are the options of /itemdb memento-search.
type MementoSearchOptions struct {
	Memento       string
	Edition       *int64
	RecipientRank types.PrefixRank
	RecipientName string
	RecipientID   string
}

// RacingHelmSearchOptions are the options of /itemdb racinghelm-search.
type RacingHelmSearchOptions struct {
	Auction   *int64
	Bid       *int64
	Price     *int64
	BuyerRank types.PrefixRank
	BuyerName string
}

type optionMap = map[string]*discordgo.ApplicationCommandInteractionDataOption

func stringOption(options optionMap, name string) string {
	option := options[name]
	if option == nil {
		return ""
	}
	text, _ := option.Value.(string)
	return text
}

func rankOption(options optionMap, name string) types.PrefixRank {
	return types.PrefixRank(stringOption(options, name))
}

func intOption(options optionMap, name string) *int64 {
	option := options[name]
	if option == nil || option.Value == nil {
		return nil
	}
	var value int64
	switch typed := option.Value.(type) {
	case float64:
		value = int64(typed)
	case int64:
		value = typed
	case int:
		value = int64(typed)
	case string:
		parsed, err := strconv.ParseInt(typed, 10, 64)
		if err != nil {
			return nil
		}
		value = parsed
	default:
		return nil
	}
	return &value
}

func soulSearchOptions(options optionMap) SoulSearchOptions {
	return SoulSearchOptions{
		CapturedRank:   rankOption(options, "captured_rank"),
		CapturedPlayer: stringOption(options, "captured_player"),
		CapturedByRank: rankOption(options, "captured_by_rank"),
		CapturedByName: stringOption(options, "captured_by_name"),
		CakeOwnerRank:  rankOption(options, "cake_owner_rank"),
		CakeOwnerName:  stringOption(options, "cake_owner_name"),
	}
}

func giftSearchOptions(options optionMap) GiftSearchOptions {
	return GiftSearchOptions{
		Edition:       intOption(options, "edition"),
		SenderRank:    rankOption(options, "sender_rank"),
		SenderName:    stringOption(options, "sender_name"),
		RecipientRank: rankOption(options, "recipient_rank"),
		RecipientName: stringOption(options, "recipient_name"),
	}
}

func basketSearchOptions(options optionMap) BasketSearchOptions {
	return BasketSearchOptions{
		Edition:          intOption(options, "edition"),
		BasketPlayerRank: rankOption(options, "basket_player_rank"),
		BasketPlayerName: stringOption(options, "basket_player_name"),
	}
}

func mementoSearchOptions(options optionMap) MementoSearchOptions {
	return MementoSearchOptions{
		Memento:       stringOption(options, "memento"),
		Edition:       intOption(options, "edition"),
		RecipientRank: rankOption(options, "recipient_rank"),
		RecipientName: stringOption(options, "recipient_name"),
		RecipientID:   stringOption(options, "recipient_id"),
	}
}

func racingHelmSearchOptions(options optionMap) RacingHelmSearchOptions {
	return RacingHelmSearchOptions{
		Auction:   intOption(options, "auction"),
		Bid:       intOption(options, "bid"),
		Price:     intOption(options, "price"),
		BuyerRank: rankOption(options, "buyer_rank"),
		BuyerName: stringOption(options, "buyer_name"),
	}
}

// query builds a search document in Python's key order. A nil value is
// kept, as Python kept None, and DoSearch drops it.
type query bson.D

func (q query) with(key string, value any) query {
	return append(q, bson.E{Key: key, Value: value})
}

// filter turns an empty player filter into nil.
func filter(rank types.PrefixRank, name string) any {
	if value := items.PlayerFilter(rank, name); value != nil {
		return value
	}
	return nil
}

func edition(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func optionalText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// GiftQuery builds the query for an edition item sent from one player to
// another, as Python's gift_query does.
func GiftQuery(itemID, senderField string, opts GiftSearchOptions) bson.D {
	return bson.D(query{}.
		with("itemId", itemID).
		with("extraAttributes.edition", edition(opts.Edition)).
		with(senderField, filter(opts.SenderRank, opts.SenderName)).
		with("extraAttributes.recipient_name", filter(opts.RecipientRank, opts.RecipientName)))
}

// DoSearch runs an item search and shows the first result with its buttons.
// query is any parsed JSON value, since the owner's search passes what the
// user typed; anything but a document is an error.
func (c *Cog) DoSearch(ctx context.Context, inter commandInteraction, query any, limit int) error {
	doc, ok := query.(bson.D)
	if !ok {
		return delivery.SendError(ctx, inter, "Invalid Query", "Provide a JSON object or an item UUID.")
	}
	search := make(bson.D, 0, len(doc))
	for _, field := range doc {
		if field.Value != nil {
			search = append(search, field)
		}
	}
	if len(search) == 1 {
		if itemID, _ := docGet(search, "itemId"); pyTruthy(itemID) {
			return delivery.SendError(ctx, inter, "Invalid Query", "You must provide search arguments!")
		}
	}
	text, err := pyJSONDumps(search)
	if err != nil {
		return err
	}
	c.logger.Info("searching item db for: " + text)
	if hasBigInt(search) {
		return errBigInt
	}
	results, err := c.items.Search(ctx, search, nil, limit)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		return inter.Send(ctx, bot.Message{Embeds: []*discordgo.MessageEmbed{embeds.MakeError(
			"No Results Found",
			"Your search yielded no items. Try broadening your search.",
		)}})
	}
	c.items.CacheItems(results)
	embed, err := c.renderer.MakeItemEmbed(ctx, results[0])
	if err != nil {
		return err
	}
	view, err := MakeItemView(results[0])
	if err != nil {
		return err
	}
	return inter.Send(ctx, bot.Message{Embeds: []*discordgo.MessageEmbed{embed}, View: view})
}

// Search is /itemdb search: an owner-only search with a JSON query, or with
// an item UUID when the text is not JSON.
func (c *Cog) Search(ctx context.Context, inter commandInteraction, text string) error {
	if !c.isOwner(inter.UserID()) {
		return delivery.SendError(ctx, inter, "Not Owner", "You must be the bot owner to use this command!")
	}
	parsed, err := pyJSONLoads(text)
	if err != nil {
		parsed = bson.D{{Key: "_id", Value: text}}
	}
	return c.DoSearch(ctx, inter, parsed, 1)
}

// SoulSearchQuery builds the query of /itemdb soul-search.
func SoulSearchQuery(opts SoulSearchOptions) types.Document {
	doc := types.Document{"itemId": "CAKE_SOUL"}
	for key, value := range map[string]any{
		"extraAttributes.captured_player":  filter(opts.CapturedRank, opts.CapturedPlayer),
		"extraAttributes.initiator_player": filter(opts.CapturedByRank, opts.CapturedByName),
		"extraAttributes.cake_owner":       filter(opts.CakeOwnerRank, opts.CakeOwnerName),
	} {
		if value != nil {
			doc[key] = value
		}
	}
	return items.SearchSoulsQuery(doc)
}

// SoulSummary returns the "Soul Search Output" embed: one field for each
// rank, the most common first. Ranks with the same count keep the
// database's order, as Python's stable sort did.
func (c *Cog) SoulSummary(results []mongostore.SoulRank) *discordgo.MessageEmbed {
	embed := embeds.AddFooter(&discordgo.MessageEmbed{
		Type:  discordgo.EmbedTypeRich,
		Title: "Soul Search Output",
		Color: constants.DefaultEmbedColor,
	})
	embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: c.catalog.ItemImage("CAKE_SOUL", "", nil)}
	sorted := slices.Clone(results)
	slices.SortStableFunc(sorted, func(a, b mongostore.SoulRank) int {
		switch {
		case a.Count > b.Count:
			return -1
		case a.Count < b.Count:
			return 1
		}
		return 0
	})
	for _, result := range sorted {
		addField(embed, result.Rank, strconv.FormatInt(result.Count, 10), true)
	}
	return embed
}

// soulResultsJSON returns the results as Python logged them.
func soulResultsJSON(results []mongostore.SoulRank) string {
	doc := make(bson.D, len(results))
	for i, result := range results {
		doc[i] = bson.E{Key: result.Rank, Value: result.Count}
	}
	text, _ := pyJSONDumps(doc)
	return text
}

// SoulSearch is /itemdb soul-search. It counts the matching Cake Souls by
// rank and pages through them when there is more than one.
func (c *Cog) SoulSearch(ctx context.Context, inter commandInteraction, opts SoulSearchOptions) error {
	query := SoulSearchQuery(opts)
	results, err := c.items.SearchSouls(ctx, query)
	if err != nil {
		return err
	}
	c.logger.Info(soulResultsJSON(results))
	if len(results) == 0 {
		return inter.Send(ctx, bot.Message{Embeds: []*discordgo.MessageEmbed{embeds.MakeError(
			"No Results Found",
			"No Cake Souls were found with this description.",
		)}})
	}
	embed := c.SoulSummary(results)
	var total int64
	for _, result := range results {
		total += result.Count
	}
	if total > 1 {
		botInter, _ := inter.(*bot.Interaction)
		view, err := NewSoulSearchView(botInter, query, int(total), embed, c.items, c.renderer)
		if err != nil {
			return err
		}
		if c.viewMade != nil {
			c.viewMade(view)
		}
		itemEmbed, err := view.CurrentEmbed(ctx)
		if err != nil {
			return err
		}
		pages := []*discordgo.MessageEmbed{embed}
		if itemEmbed != nil {
			pages = append(pages, itemEmbed)
		}
		return inter.Send(ctx, bot.Message{Embeds: embeds.FitAll(pages), View: view.View})
	}
	result, err := c.items.FindOne(ctx, query)
	if err != nil {
		return err
	}
	pages := []*discordgo.MessageEmbed{embed}
	if result != nil {
		itemEmbed, err := c.renderer.MakeItemEmbed(ctx, result)
		if err != nil {
			return err
		}
		pages = append(pages, itemEmbed)
	}
	return inter.Send(ctx, bot.Message{Embeds: embeds.FitAll(pages)})
}

// ClaySearch is /itemdb clay-search.
func (c *Cog) ClaySearch(ctx context.Context, inter commandInteraction, opts GiftSearchOptions) error {
	return c.DoSearch(ctx, inter, GiftQuery("DUECES_BUILDER_CLAY", "extraAttributes.sender", opts), 1)
}

// BasketQuery builds the query of /itemdb basket-search.
func BasketQuery(opts BasketSearchOptions) bson.D {
	return bson.D(query{}.
		with("itemId", "POTATO_BASKET").
		with("extraAttributes.basket_edition", edition(opts.Edition)).
		with("extraAttributes.basket_player_name", filter(opts.BasketPlayerRank, opts.BasketPlayerName)))
}

// BasketSearch is /itemdb basket-search.
func (c *Cog) BasketSearch(ctx context.Context, inter commandInteraction, opts BasketSearchOptions) error {
	return c.DoSearch(ctx, inter, BasketQuery(opts), 1)
}

// ElevatorSearch is /itemdb elevator-search.
func (c *Cog) ElevatorSearch(ctx context.Context, inter commandInteraction, opts GiftSearchOptions) error {
	return c.DoSearch(ctx, inter, GiftQuery("ANCIENT_ELEVATOR", "extraAttributes.sender", opts), 1)
}

// MementoQuery builds the query of /itemdb memento-search for these IDs.
func (c *Cog) MementoQuery(itemIDs []string, opts MementoSearchOptions) bson.D {
	var itemFilter any
	if len(itemIDs) == 1 {
		itemFilter = itemIDs[0]
	} else {
		list := make(bson.A, len(itemIDs))
		for i, itemID := range itemIDs {
			list[i] = itemID
		}
		itemFilter = bson.D{{Key: "$in", Value: list}}
	}
	return bson.D(query{}.
		with("itemId", itemFilter).
		with("extraAttributes.edition", edition(opts.Edition)).
		with("extraAttributes.recipient_name", filter(opts.RecipientRank, opts.RecipientName)).
		with("extraAttributes.recipient_id", optionalText(opts.RecipientID)))
}

// MementoSearch is /itemdb memento-search. A typed memento must match a
// memento's ID or name.
func (c *Cog) MementoSearch(ctx context.Context, inter commandInteraction, opts MementoSearchOptions) error {
	itemIDs := c.mementos()
	if opts.Memento != "" {
		if itemIDs = c.FindMementos(opts.Memento); len(itemIDs) == 0 {
			return delivery.SendError(ctx, inter, "Unknown Memento", "Pick a memento from the list.")
		}
	}
	return c.DoSearch(ctx, inter, c.MementoQuery(itemIDs, opts), 1)
}

// RacingHelmQuery builds the query of /itemdb racinghelm-search.
func RacingHelmQuery(opts RacingHelmSearchOptions) bson.D {
	return bson.D(query{}.
		with("itemId", "RACING_HELMET").
		with("extraAttributes.auction", edition(opts.Auction)).
		with("extraAttributes.bid", edition(opts.Bid)).
		with("extraAttributes.price", edition(opts.Price)).
		with("extraAttributes.player", filter(opts.BuyerRank, opts.BuyerName)))
}

// RacingHelmSearch is /itemdb racinghelm-search.
func (c *Cog) RacingHelmSearch(ctx context.Context, inter commandInteraction, opts RacingHelmSearchOptions) error {
	return c.DoSearch(ctx, inter, RacingHelmQuery(opts), 1)
}

// SpaceHelmSearch is /itemdb spacehelm-search.
func (c *Cog) SpaceHelmSearch(ctx context.Context, inter commandInteraction, opts GiftSearchOptions) error {
	return c.DoSearch(ctx, inter, GiftQuery("DCTR_SPACE_HELM", "extraAttributes.sender_name", opts), 1)
}

func (c *Cog) mementos() []string {
	if c.catalog == nil {
		return nil
	}
	return c.catalog.Mementos()
}

// MementoName returns a memento's name, or its ID when the catalog has no
// name for it.
func (c *Cog) MementoName(itemID string) string {
	if c.catalog == nil {
		return itemID
	}
	name, err := c.catalog.Name(itemID)
	if err != nil {
		return itemID
	}
	return name
}

// maxChoices is the most autocomplete choices Discord shows.
const maxChoices = 25

// MementoChoices offers up to 25 mementos whose name or ID contains the
// typed text. Choice names are cut to 100 characters. Mementos with the same
// name, such as the five Cake Slices of the Century, share one choice. It
// sends the name, so the search finds all of them.
func (c *Cog) MementoChoices(text string) []*discordgo.ApplicationCommandOptionChoice {
	text = strings.ToLower(text)
	choices := []*discordgo.ApplicationCommandOptionChoice{}
	byName := map[string]*discordgo.ApplicationCommandOptionChoice{}
	matches := 0
	for _, itemID := range c.mementos() {
		if matches == maxChoices {
			break
		}
		name := c.MementoName(itemID)
		if !strings.Contains(strings.ToLower(name), text) && !strings.Contains(strings.ToLower(itemID), text) {
			continue
		}
		matches++
		name = cutRunes(name, 100)
		if choice, ok := byName[name]; ok {
			choice.Value = name
			continue
		}
		choice := &discordgo.ApplicationCommandOptionChoice{Name: name, Value: itemID}
		byName[name] = choice
		choices = append(choices, choice)
	}
	return choices
}

// FindMementos returns the IDs of the mementos with this ID or name.
func (c *Cog) FindMementos(text string) []string {
	text = strings.ToLower(text)
	var itemIDs []string
	for _, itemID := range c.mementos() {
		if text == strings.ToLower(itemID) || text == strings.ToLower(c.MementoName(itemID)) {
			itemIDs = append(itemIDs, itemID)
		}
	}
	return itemIDs
}

// cutRunes returns the first n code points of text, as text[:n] does in
// Python.
func cutRunes(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	count := 0
	for index := range text {
		if count == n {
			return text[:index]
		}
		count++
	}
	return text
}

// OnButtonClick answers the "View Lore" button under an item embed with the
// item's lore, visible only to the user who pressed it.
func (c *Cog) OnButtonClick(ctx context.Context, inter *bot.Interaction) error {
	err := c.ViewLore(ctx, inter, inter.CustomID())
	var lookup *lookupError
	if errors.As(err, &lookup) {
		// Without a reply, the private "thinking" message would stay forever.
		bot.ReportCallbackError(ctx, lookup.err, inter)
		return nil
	}
	return err
}

// lookupError is a failed database lookup after the button was acknowledged.
type lookupError struct{ err error }

func (e *lookupError) Error() string { return e.err.Error() }

func (e *lookupError) Unwrap() error { return e.err }

// ViewLore is OnButtonClick for any interaction. Other buttons are ignored.
func (c *Cog) ViewLore(ctx context.Context, inter buttonInteraction, customID string) error {
	if !strings.HasPrefix(customID, LoreButtonPrefix) {
		return nil
	}
	if err := inter.Defer(ctx, bot.DeferOptions{Ephemeral: true, WithMessage: true}); err != nil {
		return err
	}
	_, uuid, _ := strings.Cut(customID, "|")
	item, err := c.items.GetItem(ctx, uuid)
	if err != nil {
		return &lookupError{err}
	}
	if len(item) == 0 {
		return inter.Send(ctx, bot.Message{
			Embeds: []*discordgo.MessageEmbed{embeds.MakeError(
				"Item Not Found",
				"This item is no longer in the database.",
			)},
			Ephemeral: true,
		})
	}
	embed, err := loreEmbed(item)
	if err != nil {
		return err
	}
	return inter.Send(ctx, bot.Message{Embeds: []*discordgo.MessageEmbed{embed}, Ephemeral: true})
}

// loreEmbed shows an item's lore without color codes in a code block.
func loreEmbed(item types.Document) (*discordgo.MessageEmbed, error) {
	var lines []string
	if lore, ok := item["lore"]; ok {
		// Python iterates the value: a list gives its lines, text its
		// characters, and a document its keys.
		var list []any
		switch {
		case isDocument(lore):
			for _, field := range docItems(lore) {
				list = append(list, field.Key)
			}
		default:
			if text, isText := lore.(string); isText {
				for _, r := range text {
					list = append(list, string(r))
				}
			} else if list, ok = listItems(lore); !ok {
				return nil, wrongType("lore", lore)
			}
		}
		lines = make([]string, len(list))
		for i, line := range list {
			text, ok := line.(string)
			if !ok {
				return nil, wrongType("lore", line)
			}
			lines[i] = format.RemoveColorCodes(text)
		}
	}
	title, err := itemTitle(item)
	if err != nil {
		return nil, err
	}
	return embeds.Fit(&discordgo.MessageEmbed{
		Type:        discordgo.EmbedTypeRich,
		Title:       title,
		Description: "```\n" + strings.Join(lines, "\n") + "```",
		Color:       constants.DefaultEmbedColor,
	}), nil
}
