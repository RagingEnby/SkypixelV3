package auctionhouse

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// The thresholds of the alert rules.
const (
	// oldItemCutoff is the newest creation time, in seconds, of an old item.
	oldItemCutoff int64 = 1575910800
	// oldItemMaxPrice is the highest starting bid of an old item alert.
	oldItemMaxPrice int64 = 100_000_000
	// cheapRedSoulPrice is the highest BIN price that pings for a red soul.
	cheapRedSoulPrice int64 = 7_500_000
	// cheapSoulPrice is the highest BIN price that pings for any cake soul.
	cheapSoulPrice int64 = 2_500_000
)

// compound returns the NBT compound at key, as Python's compound does.
func compound(data nbt.Compound, key string) (nbt.Compound, error) {
	value, ok := data.Get(key)
	if !ok {
		return nil, keyError(key)
	}
	child, ok := value.(nbt.Compound)
	if !ok {
		return nil, dataError("The item %s is not a compound tag.", key)
	}
	return child, nil
}

// optionalCompound returns the NBT compound at key, or an empty one when the
// key is missing.
func optionalCompound(data nbt.Compound, key string) (nbt.Compound, error) {
	if _, ok := data.Get(key); !ok {
		return nbt.Compound{}, nil
	}
	return compound(data, key)
}

// petLevel matches the level at the start of a pet's name, such as
// "[Lvl 57] Bat".
var petLevel = regexp.MustCompile(`^\[Lvl (\d+)\]`)

// petImageID returns the id to render an item with. Every pet has the item id
// PET, so a pet uses PET_ and its type, such as PET_BAT. A pet without a type
// stays PET.
func petImageID(itemID string, attributes nbt.Compound) string {
	if itemID != "PET" {
		return itemID
	}
	info, _ := attributes.Child("petInfo")
	petType, _ := info.String("type")
	if petType == "" {
		return itemID
	}
	return "PET_" + url.PathEscape(petType)
}

// petLevelQuery returns the query that gives the item render a pet's level,
// or "" when the auction name has no level.
func petLevelQuery(name string) string {
	match := petLevel.FindStringSubmatch(format.RemoveColorCodes(name))
	if match == nil {
		return ""
	}
	return "?lvl=" + match[1]
}

// extraAttributes returns the item's tag.ExtraAttributes.
func extraAttributes(item nbt.Compound) (nbt.Compound, error) {
	tag, err := optionalCompound(item, "tag")
	if err != nil {
		return nil, err
	}
	return optionalCompound(tag, "ExtraAttributes")
}

// itemColor returns the item's tag.display.color. ok is false when it has
// none.
func itemColor(item nbt.Compound) (color int, ok bool, err error) {
	tag, err := optionalCompound(item, "tag")
	if err != nil {
		return 0, false, err
	}
	display, err := optionalCompound(tag, "display")
	if err != nil {
		return 0, false, err
	}
	value, found := display.Get("color")
	if !found {
		return 0, false, nil
	}
	color, ok = value.(int)
	if !ok {
		return 0, false, &DataError{Message: "The item color is not a number."}
	}
	return color, true, nil
}

// hexCode prints a color as six uppercase hex digits. Python's color &
// 0xFFFFFF keeps the low 24 bits, which Go's & does too for a negative int.
func hexCode(color int) string {
	return fmt.Sprintf("%06X", color&0xFFFFFF)
}

// itemText returns a text tag, or "" when the tag is missing or empty.
func itemText(data nbt.Compound, key string) (string, error) {
	value, _ := data.Get(key)
	if !truthy(value) {
		return "", nil
	}
	text, ok := value.(string)
	if !ok {
		return "", dataError("The item %s is not text.", key)
	}
	return text, nil
}

// itemTimestamp returns the item's creation time in seconds, or 0 when it
// has none.
func itemTimestamp(attributes nbt.Compound) (int64, error) {
	value, _ := attributes.Get("timestamp")
	if !truthy(value) {
		return 0, nil
	}
	switch v := value.(type) {
	case string:
		return format.NormalizeTimestampText(v)
	case int:
		return format.NormalizeTimestamp(int64(v)), nil
	}
	return 0, &DataError{Message: "The item timestamp is not text or a number."}
}

// auctionNumber returns a numeric auction field.
func auctionNumber(record bson.D, key string) (number, error) {
	value, ok := lookup(record, key)
	if !ok {
		return number{}, keyError(key)
	}
	return asNumber(value, key)
}

// auctionText returns a text auction field.
func auctionText(record bson.D, key string) (string, error) {
	value, ok := lookup(record, key)
	if !ok {
		return "", keyError(key)
	}
	text, isText := value.(string)
	if !isText {
		return "", dataError("The auction %s is not text.", key)
	}
	return text, nil
}

// auctionField returns a field that must be present, like auction[key].
func auctionField(record bson.D, key string) (any, error) {
	value, ok := lookup(record, key)
	if !ok {
		return nil, keyError(key)
	}
	return value, nil
}

// auctionInfo holds the fields of an auction that the alert rules read. It
// is the port of Python's AuctionInfo. A zero value stands for Python's None
// where 0 and "" cannot occur or act the same.
type auctionInfo struct {
	auction    bson.D
	item       nbt.Compound
	attributes nbt.Compound
	// itemID is "" when the item id is missing or not text.
	itemID string
	// timestamp is the creation time in seconds, 0 for none.
	timestamp int64
	// hexCode is "" when the item has no color.
	hexCode string
	// exotic is "" when the color is not exotic.
	exotic types.ExoticType
	// edition is 0 when the item has no numeric edition.
	edition   int
	accessory bool
}

// readInfo ports AuctionInfo.read.
func (t *Tracker) readInfo(record bson.D, item nbt.Compound) (*auctionInfo, error) {
	attributes, err := extraAttributes(item)
	if err != nil {
		return nil, err
	}
	info := &auctionInfo{auction: record, item: item, attributes: attributes}
	itemID, _ := attributes.Get("id")
	info.itemID, _ = itemID.(string)
	color, hasColor, err := itemColor(item)
	if err != nil {
		return nil, err
	}
	if hasColor {
		info.hexCode = hexCode(color)
	}
	edition, ok := attributes.Get("edition")
	if !ok {
		edition, _ = attributes.Get("basket_edition")
	}
	editionNumber, isInt := edition.(int)
	if truthy(edition) && !isInt {
		return nil, &DataError{Message: "The item edition is not a number."}
	}
	info.edition = editionNumber
	if info.timestamp, err = itemTimestamp(attributes); err != nil {
		return nil, err
	}
	if dyed, _ := attributes.Get("dye_item"); info.itemID != "" && info.hexCode != "" && !truthy(dyed) {
		// The dye check is done here, so no extra attributes are passed.
		if exotic, ok := t.catalog.Colors().ExoticType(info.itemID, info.hexCode, nil); ok {
			info.exotic = exotic
		}
	}
	category, _ := lookup(record, "category")
	info.accessory = category == "accessories"
	if !info.accessory {
		if categories, ok := lookup(record, "categories"); ok {
			if list, isList := categories.(bson.A); isList {
				for _, entry := range list {
					if entry == "accessories" {
						info.accessory = true
						break
					}
				}
			}
		}
	}
	return info, nil
}

// rule is one auction alert: when it fires, where it goes, and what it adds.
// decorate changes the shared auction embed and may return the message
// text, such as role pings. thread returns an extra destination for the
// same message.
type rule struct {
	// graphic replaces decorate. It returns the image, the ping, and the
	// embeds to send under the auction embed.
	graphic  func(context.Context, *Tracker, *discordgo.MessageEmbed, *auctionInfo) (*store.Alert, error)
	name     string
	matches  func(t *Tracker, info *auctionInfo) (bool, error)
	channel  int64
	decorate func(ctx context.Context, t *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error)
	thread   func(info *auctionInfo) (parent, thread int64, ok bool)
}

// rules is Python's RULES, in the same order.
var rules = [...]rule{
	{
		name: "admin_spawned",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			tag, _ := info.attributes.Get("originTag")
			return inStringSet(tag, constants.AdminOriginTags)
		},
		channel:  constants.AdminSpawnedItemsChannel,
		decorate: addOriginTag,
	},
	{
		name: "og_reforge",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			if info.accessory {
				return false, nil
			}
			modifier, _ := info.attributes.Get("modifier")
			return inStringSet(modifier, constants.OGReforges)
		},
		channel:  constants.OGReforgesChannel,
		decorate: addReforge,
	},
	{
		name: "semi_og_reforge",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			modifier, ok := info.attributes.Get("modifier")
			return info.accessory && ok && modifier != "none", nil
		},
		channel:  constants.SemiOGReforgesChannel,
		decorate: addReforge,
	},
	{
		name: "poi",
		matches: func(t *Tracker, info *auctionInfo) (bool, error) {
			seller, err := auctionField(info.auction, "auctioneer")
			if err != nil {
				return false, err
			}
			if uuid, ok := seller.(string); ok {
				return t.poi.Contains(uuid), nil
			}
			return false, unhashable(seller)
		},
		channel:  constants.POIAuctionsChannel,
		decorate: showRankname,
	},
	{
		name: "old_item",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			if info.timestamp == 0 || info.timestamp > oldItemCutoff {
				return false, nil
			}
			price, err := auctionNumber(info.auction, "starting_bid")
			return err == nil && price.atMost(oldItemMaxPrice), err
		},
		channel:  constants.OldItemAuctionsChannel,
		decorate: addCreationDate,
	},
	{
		name: "seymour",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			_, seymour := constants.SeymourIDs[info.itemID]
			return seymour && info.hexCode != "", nil
		},
		channel: constants.SeymourAuctionsChannel,
		graphic: addSeymourMatches,
	},
	{
		name: "exotic",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			return info.exotic != "" && info.hexCode != "", nil
		},
		channel:  constants.ExoticAuctionsChannel,
		decorate: addExoticType,
		thread:   exoticThread,
	},
	{
		name: "cake_soul",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			return info.itemID == "CAKE_SOUL", nil
		},
		channel:  constants.CakeSoulAuctionsChannel,
		decorate: describeCakeSoul,
	},
	{
		name: "editioned",
		matches: func(_ *Tracker, info *auctionInfo) (bool, error) {
			return info.edition > 0, nil
		},
		channel:  constants.EditionedAuctionsChannel,
		decorate: addEdition,
	},
}

// matchingRules returns the rules that fire for an auction, in order. A rule
// whose check fails stops the auction, as an exception in Python's list
// comprehension did.
func (t *Tracker) matchingRules(info *auctionInfo) ([]*rule, error) {
	var matched []*rule
	for i := range rules {
		ok, err := rules[i].matches(t, info)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, &rules[i])
		}
	}
	return matched, nil
}

func inlineField(name, value string) *discordgo.MessageEmbedField {
	return &discordgo.MessageEmbedField{Name: name, Value: value, Inline: true}
}

func addField(embed *discordgo.MessageEmbed, name, value string) {
	embed.Fields = append(embed.Fields, inlineField(name, value))
}

// makeAuctionEmbed ports make_auction_embed: the embed every auction alert
// starts from.
func (t *Tracker) makeAuctionEmbed(ctx context.Context, record bson.D, item nbt.Compound) (*discordgo.MessageEmbed, error) {
	tag, err := optionalCompound(item, "tag")
	if err != nil {
		return nil, err
	}
	color, hasColor, err := itemColor(item)
	if err != nil {
		return nil, err
	}
	tier, ok := lookup(record, "tier")
	if !ok {
		tier = "COMMON"
	}
	uuid, err := auctionField(record, "uuid")
	if err != nil {
		return nil, err
	}
	name, err := auctionField(record, "item_name")
	if err != nil {
		return nil, err
	}
	embed := &discordgo.MessageEmbed{
		Type: discordgo.EmbedTypeRich,
		URL:  fmt.Sprintf(constants.AuctionURL, pyStr(uuid)),
	}
	if name != nil {
		embed.Title = pyStr(name)
	}
	hex := ""
	if hasColor {
		embed.Color = color & 0xFFFFFF
		hex = hexCode(color)
	} else if rarity, ok := tier.(string); ok {
		embed.Color = constants.RarityColors[rarity]
	}
	attributes, err := optionalCompound(tag, "ExtraAttributes")
	if err != nil {
		return nil, err
	}
	itemID, ok := attributes.Get("id")
	if !ok {
		itemID = "DIRT"
	}
	var durability *int
	if damage, ok := item.Get("Damage"); ok {
		if n, isInt := damage.(int); isInt {
			durability = &n
		}
	}
	image := t.catalog.ItemImage(petImageID(pyStr(itemID), attributes), hex, durability)
	if itemID == "PET" {
		image += petLevelQuery(embed.Title)
	}
	embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: image}
	footer, err := auctionText(record, "uuid")
	if err != nil {
		return nil, err
	}
	embed.Footer = &discordgo.MessageEmbedFooter{Text: "/viewauction " + footer}
	bin, err := auctionField(record, "bin")
	if err != nil {
		return nil, err
	}
	fieldName := "Starting Bid"
	if truthy(bin) {
		fieldName = "Price"
	}
	price, err := auctionNumber(record, "starting_bid")
	if err != nil {
		return nil, err
	}
	shown, err := price.numerize()
	if err != nil {
		return nil, err
	}
	addField(embed, fieldName, shown)
	if !truthy(bin) {
		bid, _ := auctionBid(record)
		// Look the bidder up beside the seller, so the alert waits for the
		// slower one and not for both.
		field := inlineField(embeds.CurrentBidField, "")
		embed.Fields = append(embed.Fields, field)
		var wg sync.WaitGroup
		wg.Go(func() { field.Value = embeds.CurrentBid(bid.Bid, t.bidderName(ctx, bid.Bidder), bid.BidAt) })
		defer wg.Wait()
		end, err := auctionNumber(record, "end")
		if err != nil {
			return nil, err
		}
		addField(embed, "Auction End", "<t:"+end.floorDiv1000().String()+":R>")
	}
	seller, err := auctionField(record, "auctioneer")
	if err != nil {
		return nil, err
	}
	sellerName, err := t.sellerName(ctx, record, seller)
	if err != nil {
		return nil, err
	}
	embed.Author = &discordgo.MessageEmbedAuthor{
		Name:    sellerName,
		IconURL: fmt.Sprintf(constants.MCHeadImage, pyStr(seller)),
		URL:     fmt.Sprintf(constants.StatsURL, pyStr(seller)),
	}
	return embed, nil
}

// sellerName returns the auctioneer's username. The alert matters more than
// the name, so a failed lookup shows the UUID instead. Only a cancelled ctx
// is returned as an error.
func (t *Tracker) sellerName(ctx context.Context, record bson.D, seller any) (string, error) {
	uuid, err := auctionText(record, "auctioneer")
	if err == nil {
		var player string
		if player, err = t.playerName(ctx, uuid); err == nil {
			return player, nil
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	t.logger.Warn(fmt.Sprintf("Cannot find the name of auctioneer %s.", pyStr(seller)), "error", err)
	return pyStr(seller), nil
}

// bidderName returns the bidder's username, or their UUID when the lookup
// fails. It is empty for an empty UUID.
func (t *Tracker) bidderName(ctx context.Context, uuid string) string {
	if uuid == "" {
		return ""
	}
	var name string
	err := safego.Call(func() (err error) {
		name, err = t.playerName(ctx, uuid)
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			t.logger.Warn(fmt.Sprintf("Cannot find the name of bidder %s.", uuid), "error", err)
		}
		return uuid
	}
	return name
}

func (t *Tracker) playerName(ctx context.Context, identifier string) (string, error) {
	player, err := t.players.Get(ctx, identifier)
	if err != nil {
		return "", err
	}
	if player == nil {
		return "", &DataError{Message: "The player lookup returned no player."}
	}
	return player.Name, nil
}

// poiAuthorName returns the seller's rank name, or their plain username if
// that fails, or their UUID if both fail. A failed rank lookup should not
// drop the auction alert. Only a cancelled ctx is returned as an error.
func (t *Tracker) poiAuthorName(ctx context.Context, uuid string) (string, error) {
	rankname, err := t.ranks.Rankname(ctx, uuid)
	if err == nil {
		return format.RemoveColorCodes(rankname), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	t.logger.Warn(fmt.Sprintf("Cannot load the rank name of %s. Using the username.", uuid), "error", err)
	name, err := t.playerName(ctx, uuid)
	if err == nil {
		return name, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	t.logger.Warn(fmt.Sprintf("Cannot load the username of %s. Using the UUID.", uuid), "error", err)
	return uuid, nil
}

func addOriginTag(_ context.Context, _ *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error) {
	tag, _ := info.attributes.Get("originTag")
	addField(embed, "Origin Tag", pyStr(tag))
	return nil, nil
}

func addReforge(_ context.Context, _ *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error) {
	modifier, _ := info.attributes.Get("modifier")
	addField(embed, "Reforge", pyStr(modifier))
	return nil, nil
}

func showRankname(ctx context.Context, t *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error) {
	uuid, err := auctionText(info.auction, "auctioneer")
	if err != nil {
		return nil, err
	}
	rankname, err := t.poiAuthorName(ctx, uuid)
	if err != nil {
		return nil, err
	}
	// The rank name replaces the whole author, so it has no stats link.
	embed.Author = &discordgo.MessageEmbedAuthor{
		Name:    rankname,
		IconURL: fmt.Sprintf(constants.MCHeadImage, uuid),
	}
	return nil, nil
}

func addCreationDate(_ context.Context, _ *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error) {
	addField(embed, "Creation Date", "<t:"+strconv.FormatInt(info.timestamp, 10)+":R>")
	return nil, nil
}

func addSeymourMatches(ctx context.Context, t *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*store.Alert, error) {
	lab, err := colors.HexToLab(info.hexCode)
	if err != nil {
		return nil, err
	}
	matches, err := t.catalog.Colors().ClosestPieces(constants.SeymourIDs[info.itemID], lab)
	if err != nil {
		return nil, err
	}
	embed.Thumbnail = nil
	embed.Image = &discordgo.MessageEmbedImage{URL: "attachment://matches.png"}
	graphic, err := renderSeymour(string(constants.SeymourIDs[info.itemID]), info.hexCode, selectSeymourMatches(matches))
	if err != nil {
		return nil, err
	}
	extra := &store.Alert{ImagePNG: graphic}
	if twins := t.seymourTwins(ctx, info); len(twins) > 0 {
		extra.Content = twinPing(constants.SeymourTwinRole)
		extra.Embeds = t.twinEmbeds(ctx, twins, info.hexCode, embed.Color)
	}
	return extra, nil
}

// seymourRow is one color in the comparison graphic.
type seymourRow struct {
	colors.Match
	// same names the other pieces with this exact hex.
	same []string
}

// leadWithShortest puts the plainest name first and drops it from the end of
// the others, so Hot Fervor Boots under Fervor Boots reads as Hot. A one-word
// name stays, so OG Fairy under Fairy does not read as OG.
func (r *seymourRow) leadWithShortest() {
	for i, name := range r.same {
		if len(name) < len(r.Name) {
			r.Name, r.same[i] = name, r.Name
		}
	}
	if strings.Contains(r.Name, " ") {
		for i, name := range r.same {
			r.same[i] = strings.TrimSuffix(name, " "+r.Name)
		}
	}
	slices.Sort(r.same)
}

// selectSeymourMatches takes nearest-first candidates within the unrounded
// distance cutoff. Pieces with the same hex share one row, so they do not use
// up the limit.
func selectSeymourMatches(matches []colors.Match) []seymourRow {
	const maxDistance = 20
	const limit = 3
	top := make([]seymourRow, 0, limit)
	seen := make(map[string]bool)
	for _, match := range matches {
		if match.Distance > maxDistance {
			break
		}
		used := false
		if family, _, hasHex := strings.Cut(match.Name, " #"); hasHex {
			switch family {
			case "Fairy", "OG Fairy", "Crystal", "Great Spook":
				used = seen[family]
				seen[family] = true
				// The row already shows the hex.
				match.Name = family
			}
		}
		if i := slices.IndexFunc(top, func(row seymourRow) bool { return row.RGB == match.RGB }); i >= 0 {
			top[i].same = append(top[i].same, match.Name)
		} else if !used && len(top) < limit {
			top = append(top, seymourRow{Match: match})
		}
	}
	for i := range top {
		top[i].leadWithShortest()
	}
	return top
}

func addExoticType(_ context.Context, _ *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error) {
	addField(embed, "Hex Code", "#"+info.hexCode)
	addField(embed, "Exotic Type", pyTitle(strings.ReplaceAll(string(info.exotic), "_", " ")))
	return nil, nil
}

func describeCakeSoul(_ context.Context, _ *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error) {
	var dye types.Dye
	hasDye := false
	if damage, ok := info.item.Get("Damage"); ok {
		if n, isInt := damage.(int); isInt {
			dye, hasDye = constants.MinecraftDyes[n]
		}
	}
	if hasDye {
		embed.Title = pyTitle(dye.ColorName) + " Cake Soul"
		embed.Color = dye.Hex
	}
	owner, err := itemText(info.attributes, "cake_owner")
	if err != nil {
		return nil, err
	}
	if owner == "" {
		owner = "None"
	}
	addField(embed, "Cake Owner", format.RemoveColorCodes(owner))
	bin, err := auctionField(info.auction, "bin")
	if err != nil {
		return nil, err
	}
	var pings []string
	if truthy(bin) {
		price, err := auctionNumber(info.auction, "starting_bid")
		if err != nil {
			return nil, err
		}
		if price.atMost(cheapRedSoulPrice) && hasDye && dye.ColorName == "red" {
			pings = append(pings, fmt.Sprintf("<@&%d>", constants.CheapRedSoulRole))
		}
		if price.atMost(cheapSoulPrice) {
			pings = append(pings, fmt.Sprintf("<@&%d>", constants.CheapSoulRole))
		}
	}
	content := strings.Join(pings, " ")
	return &content, nil
}

func addEdition(ctx context.Context, t *Tracker, embed *discordgo.MessageEmbed, info *auctionInfo) (*string, error) {
	addField(embed, "Edition", "#"+format.Commaize(int64(info.edition)))
	recipient, err := itemText(info.attributes, "recipient_name")
	if err != nil {
		return nil, err
	}
	if recipient != "" {
		addField(embed, "Recipient Name", format.EscapeMarkdown(format.RemoveColorCodes(recipient)))
	}
	if info.timestamp != 0 {
		return addCreationDate(ctx, t, embed, info)
	}
	return nil, nil
}

func exoticThread(info *auctionInfo) (parent, thread int64, ok bool) {
	thread = constants.ExoticAuctionsThreads[info.exotic]
	if thread == 0 {
		return 0, 0, false
	}
	return constants.ExoticAuctionsThreadsParent, thread, true
}

// buildAlerts ports build_alerts: the alert of one rule, and its thread
// copy when the rule has one.
func (t *Tracker) buildAlerts(ctx context.Context, r *rule, info *auctionInfo) ([]store.Alert, error) {
	embed, err := t.makeAuctionEmbed(ctx, info.auction, info.item)
	if err != nil {
		return nil, err
	}
	var content *string
	batch := []*discordgo.MessageEmbed{embed}
	var graphic []byte
	if r.graphic != nil {
		extra, err := r.graphic(ctx, t, embed, info)
		if err != nil {
			return nil, err
		}
		content, graphic = extra.Content, extra.ImagePNG
		batch = append(batch, extra.Embeds...)
	} else if content, err = r.decorate(ctx, t, embed, info); err != nil {
		return nil, err
	}
	alerts := []store.Alert{embeds.MakeAlert(r.channel, content, 0, batch...)}
	alerts[0].ImagePNG = graphic
	if r.thread != nil {
		if parent, thread, ok := r.thread(info); ok {
			alerts = append(alerts, embeds.MakeAlert(parent, content, thread, embed))
		}
	}
	if bid, ok := auctionBid(info.auction); ok {
		for i := range alerts {
			alerts[i].Auction = &bid
		}
	}
	return alerts, nil
}
