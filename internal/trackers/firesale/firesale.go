// Package firesale announces SkyBlock fire sales. It ports
// skypixel/trackers/firesaletracker.py: the fire sale API lists the current
// sales, new ones are broadcast to the fire sale subscribers, and every sale
// is uploaded to the SkyBlock.firesales collection.
package firesale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

const (
	// Name is the Python cog class name.
	Name string = "FireSaleTrackerCog"
	// Interval is the wait between polls.
	Interval time.Duration = 120 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.firesaletracker"
	// StateName is the tracker's row in the state table.
	StateName string = "firesales"
	// URL is the fire sale API.
	URL string = "https://api.hypixel.net/v2/skyblock/firesales"
	// Database and Collection name where every sale is uploaded.
	Database   string = "SkyBlock"
	Collection string = "firesales"
)

// ResponseError is an API answer or sale with the wrong shape. Its message
// is the Python ValueError text.
type ResponseError struct{ Message string }

func (e *ResponseError) Error() string { return e.Message }

// KeyError is a sale without a required key, where Python raised KeyError.
type KeyError struct{ Key string }

func (e *KeyError) Error() string { return format.PyReprString(e.Key) }

var (
	errNoSales = &ResponseError{Message: "The fire sale API did not return a sales list."}
	errNoID    = &ResponseError{Message: "A fire sale has no item id."}
)

// Sale is one fire sale without its item_id, as the API sent it. Its keys
// keep the API's order, so the saved state and the uploaded document match
// the Python bot's.
type Sale = *store.Map[json.RawMessage]

// Catalog is the part of the item catalog the alerts use.
// *catalog.Catalog implements it.
type Catalog interface {
	Name(itemID string) (string, error)
	ItemImage(itemID, color string, durability *int) string
}

// Uploads collects documents for MongoDB. Flush puts them on disk and does
// not wait for MongoDB. *uploadspool.Spool implements it.
type Uploads interface {
	Append(doc bson.D) error
	Flush(ctx context.Context) error
	Close(ctx context.Context) error
}

// Deps is what the tracker needs.
type Deps struct {
	DB            *store.DB
	HTTP          *httpx.Client
	Catalog       Catalog
	Uploads       Uploads
	Subscriptions *subscriptions.Subscriptions
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
}

// Tracker polls the fire sales.
type Tracker struct {
	state   *store.State[json.RawMessage]
	catalog Catalog
	uploads Uploads
	subs    *subscriptions.Subscriptions
	logger  *slog.Logger
	// fetch returns the current sales by item id. Tests replace it, as the
	// Python tests patched get_fire_sales.
	fetch func(ctx context.Context) (*store.Map[Sale], error)
	// now returns the current time. Tests replace it.
	now func() time.Time

	// initialized is false until the first save. Ended sales are pruned, so
	// empty state does not mean the first run. Only missing state does.
	initialized bool
}

// New loads the saved sales.
func New(ctx context.Context, deps Deps) (*Tracker, error) {
	root := deps.Logger
	if root == nil {
		root = slog.Default()
	}
	state, err := store.NewState[json.RawMessage](ctx, deps.DB, StateName)
	if err != nil {
		return nil, err
	}
	t := &Tracker{
		state:       state,
		catalog:     deps.Catalog,
		uploads:     deps.Uploads,
		subs:        deps.Subscriptions,
		logger:      logging.Named(root, LoggerName),
		now:         time.Now,
		initialized: state.Exists(),
	}
	t.fetch = func(ctx context.Context) (*store.Map[Sale], error) { return GetFireSales(ctx, deps.HTTP, URL) }
	return t, nil
}

// Name returns the Python cog class name.
func (t *Tracker) Name() string { return Name }

// Interval returns the wait between polls.
func (t *Tracker) Interval() time.Duration { return Interval }

// Logger returns the tracker's module logger.
func (t *Tracker) Logger() *slog.Logger { return t.logger }

// Close closes the upload queue, which uploads what it still holds.
func (t *Tracker) Close(ctx context.Context) error {
	if t.uploads == nil {
		return nil
	}
	return t.uploads.Close(ctx)
}

// GetFireSales reads the sales at url, keyed by item id in the API's order.
func GetFireSales(ctx context.Context, client *httpx.Client, url string) (*store.Map[Sale], error) {
	data, err := httpx.GetJSON[json.RawMessage](ctx, client, url)
	if err != nil {
		return nil, err
	}
	return ParseFireSales(data)
}

// ParseFireSales reads a fire sale API answer.
func ParseFireSales(data []byte) (*store.Map[Sale], error) {
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil || top == nil {
		return nil, errNoSales
	}
	var listed []json.RawMessage
	if json.Unmarshal(top["sales"], &listed) != nil || listed == nil {
		return nil, errNoSales
	}
	sales := make([]Sale, len(listed))
	for i, raw := range listed {
		sale := store.NewMap[json.RawMessage](0)
		if len(raw) == 0 || raw[0] != '{' || sale.UnmarshalJSON(raw) != nil {
			return nil, errNoSales
		}
		sales[i] = sale
	}
	result := store.NewMap[Sale](len(sales))
	for _, sale := range sales {
		raw, ok := sale.Get("item_id")
		if !ok {
			return nil, &KeyError{Key: "item_id"}
		}
		var itemID string
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &itemID) != nil {
			return nil, errNoID
		}
		sale.Delete("item_id")
		result.Set(itemID, sale)
	}
	return result, nil
}

// Poll uploads every sale, saves new ones, forgets ended ones, and
// announces new sales once the tracker has saved state.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	sales, err := t.fetch(ctx)
	if err != nil {
		return 0, err
	}
	data := t.state.Data()
	initialized := t.initialized || data.Len() > 0
	var newEmbeds []*discordgo.MessageEmbed
	newSales := store.NewMap[json.RawMessage](0)
	for itemID, sale := range sales.All() {
		if err := t.logFireSale(itemID, sale); err != nil {
			return 0, err
		}
		if data.Has(itemID) {
			continue
		}
		if initialized {
			embed, err := t.FireSaleEmbed(itemID, sale)
			if err != nil {
				return 0, err
			}
			newEmbeds = append(newEmbeds, embed)
		}
		encoded, err := sale.MarshalJSON()
		if err != nil {
			return 0, err
		}
		newSales.Set(itemID, encoded)
	}
	var alerts []store.Alert
	if len(newEmbeds) > 0 {
		alerts = t.send(newEmbeds)
	}
	// Forget ended sales so a later sale of the same item is announced.
	now := float64(t.now().UnixNano()) / 1e6
	kept := store.NewMap[json.RawMessage](data.Len() + newSales.Len())
	for itemID, raw := range data.All() {
		end, ok := saleEnd(raw)
		if sales.Has(itemID) || !ok || end > now {
			kept.Set(itemID, raw)
		}
	}
	pruned := kept.Len() != data.Len()
	if newSales.Len() > 0 || pruned || !t.initialized {
		for itemID, raw := range newSales.All() {
			kept.Set(itemID, raw)
		}
		if err := t.state.Replace(ctx, kept, alerts); err != nil {
			return 0, err
		}
		t.initialized = true
	}
	if t.uploads == nil {
		return 0, nil
	}
	return 0, t.uploads.Flush(ctx)
}

func (t *Tracker) send(embedList []*discordgo.MessageEmbed) []store.Alert {
	var channels subscriptions.Channels
	if t.subs != nil {
		channels = t.subs.FireSale
	}
	return embeds.BroadcastAll(channels, embedList, true)
}

// logFireSale queues the sale for upload, with the item id as _id after
// the sale's own keys.
func (t *Tracker) logFireSale(itemID string, sale Sale) error {
	if t.uploads == nil {
		return nil
	}
	doc := make(bson.D, 0, sale.Len()+1)
	for key, raw := range sale.All() {
		value, err := bsonValue(raw)
		if err != nil {
			return fmt.Errorf("encode fire sale %s: %w", itemID, err)
		}
		doc = append(doc, bson.E{Key: key, Value: value})
	}
	doc = append(doc, bson.E{Key: "_id", Value: itemID})
	return t.uploads.Append(doc)
}

// saleEnd returns a saved sale's end time when it is a number.
func saleEnd(raw json.RawMessage) (float64, bool) {
	var sale map[string]json.RawMessage
	if json.Unmarshal(raw, &sale) != nil {
		return 0, false
	}
	value, ok := number(sale["end"])
	if !ok {
		return 0, false
	}
	return value.float, true
}

// saleNumber is a JSON number as Python held it: an int or a float.
type saleNumber struct {
	isFloat bool
	// int is the value of an int. Python ints have no size limit, so a
	// value past int64 is kept as text.
	int   *big.Int
	float float64
}

// number reads a JSON number. ok is false for anything else.
func number(raw json.RawMessage) (saleNumber, bool) {
	if len(raw) == 0 || !(raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		return saleNumber{}, false
	}
	text := string(raw)
	if !strings.ContainsAny(text, ".eE") {
		value, ok := new(big.Int).SetString(text, 10)
		if !ok {
			return saleNumber{}, false
		}
		float, _ := new(big.Float).SetInt(value).Float64()
		return saleNumber{int: value, float: float}, true
	}
	// Python reads an out-of-range float as inf, as ParseFloat does.
	value, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return saleNumber{}, false
	}
	return saleNumber{isFloat: true, float: value}, true
}

// commaize prints the number as Python's f"{num:,}".
func (n saleNumber) commaize() string {
	if n.isFloat {
		return format.CommaizeFloat(n.float)
	}
	if n.int.IsInt64() {
		return format.Commaize(n.int.Int64())
	}
	text := n.int.String()
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	var out strings.Builder
	for i, digit := range text {
		if i > 0 && (len(text)-i)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(digit)
	}
	return sign + out.String()
}

// seconds prints the millisecond time divided by 1000 as Python's
// value // 1000: an int for an int, and a float for a float.
func (n saleNumber) seconds() string {
	if n.isFloat {
		return format.PyFloat(math.Floor(n.float / 1000))
	}
	quotient := new(big.Int)
	modulus := new(big.Int)
	quotient.DivMod(n.int, big.NewInt(1000), modulus)
	return quotient.String()
}

func saleNumberField(sale Sale, key string) (saleNumber, error) {
	raw, ok := sale.Get(key)
	if !ok {
		return saleNumber{}, &KeyError{Key: key}
	}
	value, ok := number(raw)
	if !ok {
		return saleNumber{}, &ResponseError{Message: fmt.Sprintf("The fire sale %s is not a number.", key)}
	}
	return value, nil
}

// FireSaleEmbed returns the "New Fire Sale Added!" embed for one sale.
func (t *Tracker) FireSaleEmbed(itemID string, sale Sale) (*discordgo.MessageEmbed, error) {
	return FireSaleEmbed(t.catalog, itemID, sale)
}

// FireSaleEmbed returns the "New Fire Sale Added!" embed for one sale.
func FireSaleEmbed(catalog Catalog, itemID string, sale Sale) (*discordgo.MessageEmbed, error) {
	item := "`" + itemID + "`"
	if catalog != nil {
		if name, err := catalog.Name(itemID); err == nil {
			item = fmt.Sprintf("%s (`%s`)", name, itemID)
		}
	}
	var values [4]saleNumber
	for i, key := range [...]string{"amount", "price", "start", "end"} {
		value, err := saleNumberField(sale, key)
		if err != nil {
			return nil, err
		}
		values[i] = value
	}
	amount, price, start, end := values[0], values[1], values[2], values[3]
	embed := embeds.AddFooter(&discordgo.MessageEmbed{
		Type:  discordgo.EmbedTypeRich,
		Title: "New Fire Sale Added!",
		Description: strings.Join([]string{
			"**Item:** " + item,
			"**Amount:** `" + amount.commaize() + "`",
			"**Price:** `" + price.commaize() + "` gems",
			fmt.Sprintf("**Starts:** <t:%s> (<t:%s:R>)", start.seconds(), start.seconds()),
			fmt.Sprintf("**Ends:** <t:%s> (<t:%s:R>)", end.seconds(), end.seconds()),
		}, "\n"),
		Color: constants.DefaultEmbedColor,
	})
	image := fmt.Sprintf(constants.ItemImage, itemID)
	if catalog != nil {
		image = catalog.ItemImage(itemID, "", nil)
	}
	embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: image}
	return embed, nil
}

// bsonValue converts a JSON value to the BSON value pymongo writes for the
// Python value json.loads makes of it: objects keep their key order, ints
// that fit in 32 bits are int32, larger ones int64, and other numbers are
// doubles.
func bsonValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return readBSON(decoder)
}

func readBSON(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch value := token.(type) {
	case json.Delim:
		switch value {
		case '{':
			doc := bson.D{}
			for decoder.More() {
				token, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := token.(string)
				if !ok {
					return nil, fmt.Errorf("unexpected JSON object key %v", token)
				}
				item, err := readBSON(decoder)
				if err != nil {
					return nil, err
				}
				doc = append(doc, bson.E{Key: key, Value: item})
			}
			_, err := decoder.Token()
			return doc, err
		case '[':
			list := bson.A{}
			for decoder.More() {
				item, err := readBSON(decoder)
				if err != nil {
					return nil, err
				}
				list = append(list, item)
			}
			_, err := decoder.Token()
			return list, err
		}
		return nil, fmt.Errorf("unexpected JSON delimiter %v", value)
	case json.Number:
		text := value.String()
		if !strings.ContainsAny(text, ".eE") {
			integer, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("integer %s does not fit in 64 bits: %w", text, err)
			}
			if integer >= math.MinInt32 && integer <= math.MaxInt32 {
				return int32(integer), nil
			}
			return integer, nil
		}
		float, err := strconv.ParseFloat(text, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, err
		}
		return float, nil
	default:
		// Strings, booleans, and null map to themselves.
		return value, nil
	}
}
