// Package catalog loads the SkyBlock item catalog and answers questions about
// items. It ports skypixel/clients/hypixel.py and the item image helpers in
// skypixel/embed_utils.py.
//
// Python keeps the catalog in module globals. Here a Catalog holds it as an
// immutable snapshot that Load replaces in one step, so readers never see a
// half-loaded catalog and can read while a refresh runs.
package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

const (
	// itemsPath is appended to the RagingEnby API URL.
	itemsPath string = "/hypixel/skyblock/items"
	// FallbackURL is the Hypixel API, used when the RagingEnby API fails.
	FallbackURL string = "https://api.hypixel.net/v2/resources/skyblock/items"
	// cacheFile is the copy of the catalog in the storage folder.
	cacheFile string = "items.json"
)

// The validation errors. Each message is the Python ValueError text.
var (
	ErrNoItems = &types.ItemError{Message: "The item API did not return a nonempty items list."}
	ErrItemID  = types.ErrItemID
)

// LoadError is returned by Load when neither API nor the cache has a usable
// catalog. Its message is the Python RuntimeError text, and Err is why the
// cache could not be used.
type LoadError struct{ Err error }

func (e *LoadError) Error() string {
	return "Cannot load item data from either API or the local cache."
}

// Unwrap returns why the cache could not be used.
func (e *LoadError) Unwrap() error { return e.Err }

// UnknownItemError is returned for an item id that is not in the catalog,
// where Python raises KeyError.
type UnknownItemError struct{ ID string }

func (e *UnknownItemError) Error() string { return fmt.Sprintf("%q", e.ID) }

// MissingFieldError is returned when a catalog item has no text in a field.
// Its message is the Python ValueError text.
type MissingFieldError struct{ ID, Field string }

func (e *MissingFieldError) Error() string {
	return fmt.Sprintf("Item %s has no %s.", e.ID, e.Field)
}

// snapshot is one loaded catalog. It is never changed after it is built.
type snapshot struct {
	items    []types.SkyblockItem
	byID     map[string]int
	mementos []string
	colors   *colors.Table
}

// Catalog is the item catalog. It is safe for concurrent use.
type Catalog struct {
	client *httpx.Client
	logger *slog.Logger
	// colorLogger gets the color table's warnings.
	colorLogger *slog.Logger
	// The URLs are fields so tests can point them at a local server.
	itemsURL    string
	fallbackURL string
	current     atomic.Pointer[snapshot]
	// loading lets one Load run at a time.
	loading sync.Mutex
}

// New returns an empty catalog. Call Load before reading items. Until then
// the color table has only the built-in colors, as in Python before the
// catalog loads.
func New(client *httpx.Client, logger *slog.Logger) *Catalog {
	if logger == nil {
		logger = slog.Default()
	}
	c := &Catalog{
		client:      client,
		logger:      logger.With("component", "hypixel"),
		colorLogger: logger.With("component", "colors"),
		itemsURL:    client.APIURL() + itemsPath,
		fallbackURL: FallbackURL,
	}
	c.current.Store(&snapshot{byID: map[string]int{}, colors: colors.NewTable(nil, c.colorLogger)})
	return c
}

// ValidateItems checks an item API response or cache file: a JSON object
// whose "items" is a nonempty list of objects with text ids. It returns the
// items in order.
func ValidateItems(data []byte) ([]types.SkyblockItem, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return nil, ErrNoItems
	}
	raw := bytes.TrimSpace(top["items"])
	if len(raw) == 0 || raw[0] != '[' {
		return nil, ErrNoItems
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || len(entries) == 0 {
		return nil, ErrNoItems
	}
	items := make([]types.SkyblockItem, len(entries))
	for i, entry := range entries {
		if err := items[i].UnmarshalJSON(entry); err != nil {
			return nil, ErrItemID
		}
	}
	return items, nil
}

// Initialize replaces the catalog with items, as Python's initialize does.
func (c *Catalog) Initialize(items []types.SkyblockItem) error {
	if len(items) == 0 {
		return ErrNoItems
	}
	next := &snapshot{
		items: slices.Clone(items),
		byID:  make(map[string]int, len(items)),
	}
	for i, item := range next.items {
		item = normalizeLeatherSlot(item)
		next.items[i] = item
		next.byID[item.ID] = i
		if item.Category.IsText() && item.Category.Text == "MEMENTO" {
			next.mementos = append(next.mementos, item.ID)
		}
	}
	next.colors = colors.NewTable(next.items, c.colorLogger)
	c.current.Store(next)
	return nil
}

// Hypixel sometimes reports the same material and category for different
// pieces of a set. Use an explicit armor slot at the end of a leather item's ID.
func normalizeLeatherSlot(item types.SkyblockItem) types.SkyblockItem {
	if !item.Material.IsText() {
		return item
	}
	switch item.Material.Text {
	case "LEATHER_HELMET", "LEATHER_CHESTPLATE", "LEATHER_LEGGINGS", "LEATHER_BOOTS":
		_, slot, _ := strings.Cut(item.Material.Text, "_")
		if i := strings.LastIndexByte(item.ID, '_'); i >= 0 {
			switch idSlot := item.ID[i+1:]; idSlot {
			case "HELMET", "CHESTPLATE", "LEGGINGS", "BOOTS":
				if slot != idSlot {
					item.Material.Text = "LEATHER_" + idSlot
					item.Category = types.OptionalText{Text: idSlot, State: types.TextSet}
				}
			}
		}
	}
	return item
}

// Load fetches the catalog from the RagingEnby API, then from the Hypixel
// API, and saves it to items.json in storageDir. When both fail it reads
// items.json instead. It fails only when no source works, or when ctx ends
// or the HTTP client is closed.
func (c *Catalog) Load(ctx context.Context, storageDir string) error {
	c.loading.Lock()
	defer c.loading.Unlock()
	cachePath := filepath.Join(storageDir, cacheFile)
	for _, url := range []string{c.itemsURL, c.fallbackURL} {
		items, err := c.fetch(ctx, url)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, httpx.ErrClosed) {
				return err
			}
			c.logger.Warn(fmt.Sprintf("Cannot load item data from %s.", url), "error", err)
			continue
		}
		if err := c.Initialize(items); err != nil {
			return err
		}
		if err := store.WriteJSON(ctx, cachePath, cacheDocument{Items: items}, 2); err != nil {
			c.logger.Error(fmt.Sprintf("Cannot cache item data in %s.", cachePath), "error", err)
		}
		return nil
	}
	items, err := readCache(cachePath)
	if err != nil {
		return &LoadError{Err: err}
	}
	c.logger.Warn(fmt.Sprintf("Both item APIs are unavailable. Using %s.", cachePath))
	return c.Initialize(items)
}

// cacheDocument is the items.json layout: {"items": [...]}.
type cacheDocument struct {
	Items []types.SkyblockItem `json:"items"`
}

func (c *Catalog) fetch(ctx context.Context, url string) ([]types.SkyblockItem, error) {
	response, err := c.client.Get(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := response.Check(); err != nil {
		return nil, err
	}
	return ValidateItems(response.Body)
}

func readCache(path string) ([]types.SkyblockItem, error) {
	document, err := store.ReadJSON(path)
	if err != nil {
		return nil, err
	}
	data, err := document.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return ValidateItems(data)
}

func (c *Catalog) state() *snapshot { return c.current.Load() }

// Items returns the catalog in API order. The slice is shared; do not
// change it.
func (c *Catalog) Items() []types.SkyblockItem { return c.state().items }

// Mementos returns the ids of items in the MEMENTO category, in API order.
// The slice is shared; do not change it.
func (c *Catalog) Mementos() []string { return c.state().mementos }

// Colors returns the color table built from the current catalog.
func (c *Catalog) Colors() *colors.Table { return c.state().colors }

// Item returns the catalog entry for an id. A repeated id gives its last
// entry, as in Python.
func (c *Catalog) Item(itemID string) (types.SkyblockItem, bool) {
	s := c.state()
	index, ok := s.byID[itemID]
	if !ok {
		return types.SkyblockItem{}, false
	}
	return s.items[index], true
}

func (c *Catalog) field(itemID, name string, pick func(types.SkyblockItem) types.OptionalText) (string, error) {
	item, ok := c.Item(itemID)
	if !ok {
		return "", &UnknownItemError{ID: itemID}
	}
	value := pick(item)
	if !value.IsText() || value.Text == "" {
		return "", &MissingFieldError{ID: itemID, Field: name}
	}
	return value.Text, nil
}

// Material returns the Minecraft material of an item, such as
// "LEATHER_HELMET". It fails with *UnknownItemError or *MissingFieldError.
func (c *Catalog) Material(itemID string) (string, error) {
	return c.field(itemID, "material", func(item types.SkyblockItem) types.OptionalText { return item.Material })
}

// Name returns the display name of an item. It fails with *UnknownItemError
// or *MissingFieldError.
func (c *Catalog) Name(itemID string) (string, error) {
	return c.field(itemID, "name", func(item types.SkyblockItem) types.OptionalText { return item.Name })
}

// ItemImage returns the image URL for an item, as Python's
// embed_utils.get_item_image does. A cake soul with a dye damage value from 0
// to 15 uses that dye's image. A leather item with a color uses a dyed
// leather render. Anything else uses the plain item image. durability may be
// nil.
func (c *Catalog) ItemImage(itemID, color string, durability *int) string {
	if itemID == "CAKE_SOUL" && durability != nil {
		if dye, ok := constants.MinecraftDyes[*durability]; ok {
			return dye.Image
		}
	}
	plain := fmt.Sprintf(constants.ItemImage, itemID)
	if color == "" {
		return plain
	}
	material, err := c.Material(itemID)
	if err != nil {
		c.logger.Debug(fmt.Sprintf("Cannot find a material for item %s.", itemID))
		return plain
	}
	slot, ok := strings.CutPrefix(material, "LEATHER_")
	if !ok {
		return plain
	}
	return fmt.Sprintf(constants.LeatherImage, strings.ToLower(slot), color)
}

// ToMCText returns the URL of an image of text rendered in the Minecraft
// font, as Python's embed_utils.to_mc_text does.
func ToMCText(text string) string {
	return fmt.Sprintf(constants.MCTextImage, quote(text))
}

// quote percent-encodes text as Python's urllib.parse.quote does with its
// default safe="/": letters, digits, "_.-~", and "/" stay, and every other
// byte of the UTF-8 text becomes %XX.
func quote(text string) string {
	const hexDigits = "0123456789ABCDEF"
	var out strings.Builder
	out.Grow(len(text))
	for i := range len(text) {
		b := text[i]
		if b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' ||
			b == '_' || b == '.' || b == '-' || b == '~' || b == '/' {
			out.WriteByte(b)
			continue
		}
		out.WriteByte('%')
		out.WriteByte(hexDigits[b>>4])
		out.WriteByte(hexDigits[b&0x0F])
	}
	return out.String()
}
