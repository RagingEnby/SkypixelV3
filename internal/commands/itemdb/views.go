package itemdb

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/items"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// ViewsLoggerName is the Python logger name of commands/item_views.py.
const ViewsLoggerName string = "skypixel.commands.item_views"

// RawDataURL is the item API page behind the "View Raw Data" button.
const RawDataURL string = "https://api.ragingenby.dev/items/"

// LoreButtonPrefix starts the custom id of a "View Lore" button. The item
// UUID follows it.
const LoreButtonPrefix string = "view_lore|"

// Players looks up Minecraft accounts. *mojang.Client implements it.
type Players interface {
	Bulk(ctx context.Context, identifiers []string) (map[string]*mojang.Player, error)
}

// FieldError reports an item field that is missing or has the wrong type,
// where Python raises KeyError, TypeError, or AttributeError.
type FieldError struct {
	Field string
	// Reason is "missing" or the problem with the value.
	Reason string
}

func (e *FieldError) Error() string {
	return fmt.Sprintf("item field %s: %s", e.Field, e.Reason)
}

func missingField(field string) error { return &FieldError{Field: field, Reason: "missing"} }

func wrongType(field string, value any) error {
	return &FieldError{Field: field, Reason: fmt.Sprintf("unexpected %T", value)}
}

// Renderer builds item embeds and item buttons. It is the port of
// make_item_embed and make_item_view.
type Renderer struct {
	Players Players
	Catalog *catalog.Catalog
	// Logger is the skypixel.commands.item_views logger.
	Logger *slog.Logger
}

// discordTime formats a millisecond timestamp as a Discord timestamp, or
// says that it is unknown. Python accepted any int above zero, and bool is
// an int there, so true shows as the epoch.
func discordTime(milliseconds any, style string) string {
	var value int64
	switch v := milliseconds.(type) {
	case int:
		value = int64(v)
	case int32:
		value = int64(v)
	case int64:
		value = v
	case bool:
		if v {
			value = 1
		}
	default:
		return "unknown"
	}
	if value <= 0 {
		return "unknown"
	}
	return "<t:" + strconv.FormatInt(value/1000, 10) + ":" + style + ">"
}

// itemTitle returns the item's name without color codes, as Python's
// remove_color_codes(item.get("friendlyName", item["itemId"])) does.
func itemTitle(item types.Document) (string, error) {
	itemID, ok := item["itemId"]
	if !ok {
		return "", missingField("itemId")
	}
	name := itemID
	if friendly, ok := item["friendlyName"]; ok {
		name = friendly
	}
	text, ok := name.(string)
	if !ok {
		return "", wrongType("friendlyName", name)
	}
	return format.RemoveColorCodes(text), nil
}

// playerUUID reads owner["playerUuid"] from an owner document.
func playerUUID(owner any, field string) (any, error) {
	if !isDocument(owner) {
		if owner == nil {
			return nil, missingField(field)
		}
		return nil, wrongType(field, owner)
	}
	uuid, ok := docGet(owner, "playerUuid")
	if !ok {
		return nil, missingField(field + ".playerUuid")
	}
	return uuid, nil
}

// codeBlockField lists a document's fields as "key: value" lines in a code
// block.
func codeBlockField(doc any) string {
	fields := docItems(doc)
	lines := make([]string, len(fields))
	for i, field := range fields {
		lines[i] = field.Key + ": " + pyStr(field.Value)
	}
	return "```\n" + strings.Join(lines, "\n") + "```"
}

// documentField returns a field that Python iterates with .items(), and
// whether it is set to a truthy value.
func documentField(item types.Document, field string) (any, bool, error) {
	value, ok := item[field]
	if !ok || !pyTruthy(value) {
		return nil, false, nil
	}
	if !isDocument(value) {
		return nil, false, wrongType(field, value)
	}
	return value, true, nil
}

func addField(embed *discordgo.MessageEmbed, name, value string, inline bool) {
	embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: name, Value: value, Inline: inline})
}

// MakeItemEmbed builds the embed that shows one item document. Owner names
// come from the player API; when it fails, the embed shows UUIDs.
func (r *Renderer) MakeItemEmbed(ctx context.Context, item types.Document) (*discordgo.MessageEmbed, error) {
	item = items.FixItem(item)
	allOwners, _ := listItems(item["previousOwners"])
	previousOwners := make([]any, 0, min(len(allOwners), 5))
	for i := len(allOwners) - 1; i >= 0 && len(previousOwners) < 5; i-- {
		previousOwners = append(previousOwners, allOwners[i])
	}

	currentOwner, ok := item["currentOwner"]
	if !ok {
		return nil, missingField("currentOwner")
	}
	ownerUUID, err := playerUUID(currentOwner, "currentOwner")
	if err != nil {
		return nil, err
	}
	previousUUIDs := make([]any, len(previousOwners))
	for i, po := range previousOwners {
		if !isDocument(po) {
			return nil, wrongType("previousOwners", po)
		}
		owner, ok := docGet(po, "owner")
		if !ok {
			return nil, missingField("previousOwners.owner")
		}
		if previousUUIDs[i], err = playerUUID(owner, "previousOwners.owner"); err != nil {
			return nil, err
		}
	}

	players := r.lookupPlayers(ctx, item, append([]any{ownerUUID}, previousUUIDs...))
	if err := ctx.Err(); err != nil {
		// Python's lookup let cancellation through.
		return nil, err
	}

	title, err := itemTitle(item)
	if err != nil {
		return nil, err
	}
	color, err := items.GetItemColor(item)
	if err != nil {
		return nil, err
	}
	embed := embeds.AddFooter(&discordgo.MessageEmbed{
		Type:  discordgo.EmbedTypeRich,
		Title: title,
		Color: color,
	})
	image, err := items.GetItemImage(r.Catalog, item)
	if err != nil {
		return nil, err
	}
	embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: image}

	ownerUUIDText := pyStr(ownerUUID)
	owner := players[ownerUUIDText]
	ownerName := ownerUUIDText
	author := &discordgo.MessageEmbedAuthor{URL: fmt.Sprintf(constants.StatsURL, ownerUUIDText)}
	if owner != nil {
		ownerName = owner.Name
		author.IconURL = owner.Avatar()
	}
	author.Name = ownerName
	embed.Author = author

	coflUID := "unknown"
	if value, ok := item["coflUid"]; ok {
		coflUID = pyStr(value)
	}
	id, ok := item["_id"]
	if !ok {
		return nil, missingField("_id")
	}
	addField(embed, "UUID", pyStr(id)+"\n-# **Cofl UID:** "+coflUID, false)
	addField(embed, "Current Owner",
		format.EscapeMarkdown(ownerName)+" (since "+discordTime(item["start"], "d")+")\n-# Item last seen "+discordTime(item["lastChecked"], "d"),
		false)

	if len(previousOwners) > 0 {
		lines := make([]string, len(previousOwners))
		for i, po := range previousOwners {
			uuid := pyStr(previousUUIDs[i])
			name := uuid
			if player := players[uuid]; player != nil {
				name = format.EscapeMarkdown(player.Name)
			}
			start, _ := docGet(po, "start")
			end, _ := docGet(po, "end")
			lines[i] = name + " (" + discordTime(start, "d") + " - " + discordTime(end, "d") + ")"
		}
		name := "Previous Owner"
		if len(previousOwners) != 1 {
			name = fmt.Sprintf("Previous %d Owners", len(previousOwners))
		}
		addField(embed, name, strings.Join(lines, "\n"), false)
	}

	extra, hasExtra := item["extraAttributes"]
	if hasExtra && !isDocument(extra) {
		// Python calls .items() or .get() on it.
		return nil, wrongType("extraAttributes", extra)
	}
	if pyTruthy(extra) {
		addField(embed, "Extra Attributes", codeBlockField(extra), true)
	}
	enchantments, ok, err := documentField(item, "enchantments")
	if err != nil {
		return nil, err
	}
	if ok {
		addField(embed, "Enchantments", codeBlockField(enchantments), true)
	}
	attributes, ok, err := documentField(item, "attributes")
	if err != nil {
		return nil, err
	}
	if ok {
		addField(embed, "Attributes", codeBlockField(attributes), false)
	} else {
		addField(embed, "", " ", false)
	}

	if captured, _ := docGet(extra, "captured_date"); pyTruthy(captured) {
		addField(embed, "Captured At", discordTime(captured, "d")+"\n-# "+discordTime(captured, "R"), true)
	}
	if created := item["created_at"]; pyTruthy(created) {
		addField(embed, "Creation Time", discordTime(created, "f")+"\n-# "+discordTime(created, "R"), true)
	}
	for _, field := range [...]struct{ key, name string }{
		{"rarity", "Rarity"},
		{"soulbound", "Soulbound"},
		{"reforge", "Reforge"},
	} {
		if value := item[field.key]; pyTruthy(value) {
			addField(embed, field.name, pyStr(value), true)
		}
	}
	if colour := item["colour"]; pyTruthy(colour) {
		text, ok := colour.(string)
		if !ok {
			return nil, wrongType("colour", colour)
		}
		exotic := ""
		if value := item["exoticType"]; pyTruthy(value) {
			exotic = " (" + pyStr(value) + ")"
		}
		addField(embed, "Color", "#"+text+exotic, true)
	}
	if location := item["location"]; pyTruthy(location) {
		addField(embed, "Location", pyStr(location), true)
	}
	return embeds.Fit(embed), nil
}

// lookupPlayers asks the player API for every owner. A failure is logged and
// gives no players, so the embed shows UUIDs.
func (r *Renderer) lookupPlayers(ctx context.Context, item types.Document, uuids []any) map[string]*mojang.Player {
	identifiers := make([]string, 0, len(uuids))
	for _, uuid := range uuids {
		text, ok := uuid.(string)
		if !ok {
			r.logger().Error(fmt.Sprintf("Cannot load the owners of item %s.", pyStr(item["_id"])), "error", wrongType("playerUuid", uuid))
			return nil
		}
		identifiers = append(identifiers, text)
	}
	players, err := r.Players.Bulk(ctx, identifiers)
	if err != nil {
		if ctx.Err() == nil {
			r.logger().Error(fmt.Sprintf("Cannot load the owners of item %s.", pyStr(item["_id"])), "error", err)
		}
		return nil
	}
	return players
}

func (r *Renderer) logger() *slog.Logger {
	if r.Logger == nil {
		return slog.Default()
	}
	return r.Logger
}

// itemButtons returns the "View Raw Data" link and, for an item with lore,
// the "View Lore" button.
func itemButtons(item types.Document) ([]bot.Item, error) {
	id, ok := item["_id"]
	if !ok {
		return nil, missingField("_id")
	}
	uuid, ok := id.(string)
	if !ok {
		// Python adds a str to the id.
		return nil, wrongType("_id", id)
	}
	buttons := []bot.Item{&bot.Button{
		Label: "View Raw Data",
		URL:   RawDataURL + uuid,
		Style: discordgo.LinkButton,
	}}
	if pyTruthy(item["lore"]) {
		buttons = append(buttons, &bot.Button{
			Label:    "View Lore",
			Style:    discordgo.PrimaryButton,
			CustomID: LoreButtonPrefix + uuid,
		})
	}
	return buttons, nil
}

// MakeItemView returns the buttons under an item embed. The lore button has
// no callback; the bot's button hook answers it, so it keeps working after
// the view times out.
func MakeItemView(item types.Document) (*bot.View, error) {
	buttons, err := itemButtons(item)
	if err != nil {
		return nil, err
	}
	return bot.NewView(buttons...)
}

// SoulCacheLimit is how many soul pages a SoulSearchView keeps.
const SoulCacheLimit int = 128

// soulSort orders soul pages from the newest capture, then by UUID.
var soulSort = bson.D{
	{Key: "extraAttributes.captured_date", Value: -1},
	{Key: "_id", Value: 1},
}

// SoulFinder runs the paged soul query. *mongostore.ItemRepository
// implements it.
type SoulFinder interface {
	Find(ctx context.Context, filter any, opts mongostore.FindOptions) (*mongo.Cursor, error)
}

// pageInteraction is what a page button needs from its interaction.
type pageInteraction interface {
	Defer(ctx context.Context, opts bot.DeferOptions) error
	EditOriginalMessage(ctx context.Context, msg bot.Message) (*discordgo.Message, error)
}

// SoulSearchView pages through the souls that a soul search matched, one
// item embed under the summary at a time. It is the port of SoulSearchView.
type SoulSearchView struct {
	*bot.OwnedView
	Previous *bot.Button
	Next     *bot.Button

	query     any
	mainEmbed *discordgo.MessageEmbed
	finder    SoulFinder
	logger    *slog.Logger
	// makeEmbed builds an item page. Tests replace it.
	makeEmbed  func(ctx context.Context, item types.Document) (*discordgo.MessageEmbed, error)
	cacheLimit int

	// pageMu is Python's page lock. It also guards the fields below and the
	// buttons' Disabled flags.
	pageMu     sync.Mutex
	index      int
	count      int
	itemCache  map[int]types.Document
	embedCache map[int]*discordgo.MessageEmbed
	// cacheOrder lists the cached indexes from oldest to newest, as a
	// Python dict keeps insertion order.
	cacheOrder []int
}

// NewSoulSearchView returns a view over count souls that match query. inter
// is the command interaction; only its user can press the buttons.
func NewSoulSearchView(inter *bot.Interaction, query any, count int, mainEmbed *discordgo.MessageEmbed, finder SoulFinder, renderer *Renderer) (*SoulSearchView, error) {
	view := &SoulSearchView{
		Previous:   &bot.Button{Style: discordgo.PrimaryButton, Emoji: &discordgo.ComponentEmoji{Name: "⬅️"}, Row: bot.Row(0)},
		Next:       &bot.Button{Style: discordgo.PrimaryButton, Emoji: &discordgo.ComponentEmoji{Name: "➡️"}, Row: bot.Row(0)},
		query:      query,
		count:      count,
		mainEmbed:  mainEmbed,
		finder:     finder,
		logger:     renderer.logger(),
		makeEmbed:  renderer.MakeItemEmbed,
		cacheLimit: SoulCacheLimit,
		itemCache:  map[int]types.Document{},
		embedCache: map[int]*discordgo.MessageEmbed{},
	}
	view.Previous.Callback = func(ctx context.Context, inter *bot.Interaction) error {
		return view.changeItem(ctx, inter, -1)
	}
	view.Next.Callback = func(ctx context.Context, inter *bot.Interaction) error {
		return view.changeItem(ctx, inter, 1)
	}
	owned, err := bot.NewOwnedView(inter, view.Previous, view.Next)
	if err != nil {
		return nil, err
	}
	view.OwnedView = owned
	view.updateButtons()
	return view, nil
}

// Index returns the page shown, from 0.
func (v *SoulSearchView) Index() int {
	v.pageMu.Lock()
	defer v.pageMu.Unlock()
	return v.index
}

// Count returns how many souls the view pages through. It shrinks when
// souls are removed during the search.
func (v *SoulSearchView) Count() int {
	v.pageMu.Lock()
	defer v.pageMu.Unlock()
	return v.count
}

// currentItem returns the soul at the current index, from the cache or the
// database. When the results ended early it shrinks the count, steps back
// one page, and returns nil. The caller holds pageMu.
func (v *SoulSearchView) currentItem(ctx context.Context) (types.Document, error) {
	index := v.index
	if item, ok := v.itemCache[index]; ok {
		return item, nil
	}
	cursor, err := v.finder.Find(ctx, v.query, mongostore.FindOptions{Sort: soulSort, Skip: int64(index), Limit: 1})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(context.WithoutCancel(ctx))
	if !cursor.Next(ctx) {
		if err := cursor.Err(); err != nil {
			return nil, err
		}
		v.logger.Info(fmt.Sprintf("Soul search results ended at item %d.", index))
		v.count = index
		v.index = max(index-1, 0)
		v.updateButtons()
		return nil, nil
	}
	var item types.Document
	if err := cursor.Decode(&item); err != nil {
		return nil, err
	}
	v.itemCache[index] = item
	v.cacheOrder = append(v.cacheOrder, index)
	for len(v.itemCache) > v.cacheLimit {
		oldest := v.cacheOrder[0]
		v.cacheOrder = v.cacheOrder[1:]
		delete(v.itemCache, oldest)
		delete(v.embedCache, oldest)
	}
	return item, nil
}

// CurrentEmbed returns the embed of the current page, or nil when no soul
// is left.
func (v *SoulSearchView) CurrentEmbed(ctx context.Context) (*discordgo.MessageEmbed, error) {
	v.pageMu.Lock()
	defer v.pageMu.Unlock()
	return v.currentEmbed(ctx)
}

// currentEmbed is CurrentEmbed for a caller that holds pageMu.
func (v *SoulSearchView) currentEmbed(ctx context.Context) (*discordgo.MessageEmbed, error) {
	for {
		index := v.index
		embed := v.embedCache[index]
		if embed == nil {
			item, err := v.currentItem(ctx)
			if err != nil {
				return nil, err
			}
			if len(item) == 0 {
				if v.index == index {
					return nil, nil
				}
				// The results ended early and the index moved back to the
				// last item that exists. Show that item instead.
				continue
			}
			if embed, err = v.makeEmbed(ctx, item); err != nil {
				return nil, err
			}
			v.embedCache[index] = embed
		}
		// Set the footer on each show, since the count can shrink after the
		// embed was cached.
		embed.Footer = &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("Item %d/%d", index+1, v.count)}
		return embed, nil
	}
}

// updateButtons disables the buttons at the ends of the list. The caller
// holds pageMu or owns the view alone.
func (v *SoulSearchView) updateButtons() {
	v.Previous.Disabled = v.index <= 0
	v.Next.Disabled = v.index >= v.count-1
}

// changeItem moves offset pages and shows the new page. The press is
// acknowledged before the page lock, so a second press does not time out
// while the first page loads.
func (v *SoulSearchView) changeItem(ctx context.Context, inter pageInteraction, offset int) error {
	if err := inter.Defer(ctx, bot.DeferOptions{}); err != nil {
		return err
	}
	v.pageMu.Lock()
	defer v.pageMu.Unlock()
	shown := v.index
	v.index = max(0, min(v.index+offset, v.count-1))
	embed, err := v.currentEmbed(ctx)
	if err != nil {
		// The message still shows the old item, so the next press has to
		// start from there.
		v.index = shown
		return err
	}
	v.updateButtons()
	pages := []*discordgo.MessageEmbed{v.mainEmbed}
	if embed != nil {
		pages = append(pages, embed)
	}
	if _, err := inter.EditOriginalMessage(ctx, bot.Message{Embeds: embeds.FitAll(pages), View: v.View}); err != nil {
		return err
	}
	if botInter, ok := inter.(*bot.Interaction); ok {
		v.SetMessageInteraction(botInter)
	}
	return nil
}
