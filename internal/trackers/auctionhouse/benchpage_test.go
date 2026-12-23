package auctionhouse

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

// This file builds a realistic auction page for the end-to-end test and the
// benchmarks. The page is the same on every run, so Python's results for it
// can be recorded (testdata/gen_e2e.py) and compared.

// NBT tag types.
const (
	tagEnd      byte = 0
	tagByte     byte = 1
	tagShort    byte = 2
	tagInt      byte = 3
	tagLong     byte = 4
	tagDouble   byte = 6
	tagString   byte = 8
	tagList     byte = 9
	tagCompound byte = 10
)

// short and tinyInt pick the NBT width of an int, as Hypixel's items use
// TAG_Short for Damage and TAG_Byte for Count.
type (
	short   int16
	tinyInt int8
)

func tagType(value any) byte {
	switch v := value.(type) {
	case tinyInt:
		return tagByte
	case short:
		return tagShort
	case int:
		if v >= math.MinInt32 && v <= math.MaxInt32 {
			return tagInt
		}
		return tagLong
	case float64:
		return tagDouble
	case string:
		return tagString
	case nbt.List:
		return tagList
	case nbt.Compound:
		return tagCompound
	}
	panic(fmt.Sprintf("no NBT tag for %T", value))
}

type nbtWriter struct{ buf bytes.Buffer }

func (w *nbtWriter) text(s string) {
	// The generated text is ASCII and BMP characters, where modified UTF-8
	// is plain UTF-8.
	_ = binary.Write(&w.buf, binary.BigEndian, uint16(len(s)))
	w.buf.WriteString(s)
}

func (w *nbtWriter) payload(value any) {
	switch v := value.(type) {
	case tinyInt:
		w.buf.WriteByte(byte(v))
	case short:
		_ = binary.Write(&w.buf, binary.BigEndian, int16(v))
	case int:
		if tagType(v) == tagInt {
			_ = binary.Write(&w.buf, binary.BigEndian, int32(v))
		} else {
			_ = binary.Write(&w.buf, binary.BigEndian, int64(v))
		}
	case float64:
		_ = binary.Write(&w.buf, binary.BigEndian, v)
	case string:
		w.text(v)
	case nbt.List:
		element := tagEnd
		if len(v) > 0 {
			element = tagType(v[0])
		}
		w.buf.WriteByte(element)
		_ = binary.Write(&w.buf, binary.BigEndian, int32(len(v)))
		for _, entry := range v {
			w.payload(entry)
		}
	case nbt.Compound:
		for _, entry := range v {
			w.buf.WriteByte(tagType(entry.Value))
			w.text(entry.Key)
			w.payload(entry.Value)
		}
		w.buf.WriteByte(tagEnd)
	}
}

// encodeItem returns item data as Hypixel sends it: base64 of a gzipped NBT
// file whose root holds the item list "i".
func encodeItem(item nbt.Compound) string {
	var w nbtWriter
	w.buf.WriteByte(tagCompound)
	w.text("")
	w.payload(nbt.Compound{{Key: "i", Value: nbt.List{item}}})
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	_, _ = zw.Write(w.buf.Bytes())
	_ = zw.Close()
	return base64.StdEncoding.EncodeToString(zipped.Bytes())
}

// benchPOI is a seller in the POI set of the end-to-end test.
var benchPOI = strings.Repeat("c", 32)

type benchKind struct {
	id       string
	name     string
	category string
	tier     string
	weight   int
}

var benchKinds = []benchKind{
	{"HYPERION", "Hyperion", "weapon", "LEGENDARY", 20},
	{"TERMINATOR", "Terminator", "weapon", "LEGENDARY", 10},
	{"ASPECT_OF_THE_END", "Aspect of the End", "weapon", "RARE", 20},
	{"ENCHANTED_BOOK", "Enchanted Book", "misc", "COMMON", 25},
	{"WITHER_RELIC", "Wither Relic", "accessories", "EPIC", 8},
	{"TEST_HELMET", "Leather Helmet", "armor", "COMMON", 8},
	{"VELVET_TOP_HAT", "Velvet Top Hat", "armor", "EPIC", 2},
	{"CAKE_SOUL", "Cake Soul", "misc", "SPECIAL", 2},
	{"NEW_YEAR_CAKE", "New Year Cake", "misc", "SPECIAL", 3},
	{"GOD_POTION_2", "God Potion", "consumables", "SPECIAL", 2},
}

func hexID(r *rand.Rand) string {
	const digits = "0123456789abcdef"
	var out [32]byte
	for i := range out {
		out[i] = digits[r.IntN(16)]
	}
	return string(out[:])
}

func benchItem(r *rand.Rand, kind benchKind, uuid string) nbt.Compound {
	lore := nbt.List{}
	for line := range 6 + r.IntN(14) {
		lore = append(lore, fmt.Sprintf("§7Line %d of the item lore: §a+%d §7Damage §8(%s)", line, r.IntN(500), hexID(r)[:6]))
	}
	attributes := nbt.Compound{
		{Key: "id", Value: kind.id},
		{Key: "uuid", Value: uuid},
	}
	switch r.IntN(4) {
	case 0:
		attributes = append(attributes, bson.E{Key: "timestamp", Value: fmt.Sprintf("%d/%d/%02d %d:%02d PM", 1+r.IntN(12), 1+r.IntN(28), 19+r.IntN(5), 1+r.IntN(12), r.IntN(60))})
	default:
		attributes = append(attributes, bson.E{Key: "timestamp", Value: 1_600_000_000_000 + r.IntN(100_000_000_000)})
	}
	if r.IntN(100) == 0 {
		// An old item.
		attributes = nbt.Compound(setField(bson.D(attributes), "timestamp", 1_500_000_000_000+r.IntN(1_000_000)))
	}
	if kind.category == "weapon" || kind.category == "accessories" {
		// OG reforges, and any reforge on an accessory, send alerts, so
		// they are rare here as they are on the live API.
		modifiers := []string{"fabled", "withered", "heroic", "spiritual", "gilded", "suspicious"}
		modifier := modifiers[r.IntN(len(modifiers))]
		switch {
		case r.IntN(60) == 0:
			modifier = "forceful"
		case kind.category == "accessories" && r.IntN(10) != 0:
			modifier = "none"
		}
		attributes = append(attributes, bson.E{Key: "modifier", Value: modifier})
		attributes = append(attributes, bson.E{Key: "enchantments", Value: nbt.Compound{
			{Key: "sharpness", Value: 1 + r.IntN(7)},
			{Key: "ultimate_wise", Value: 1 + r.IntN(5)},
			{Key: "critical", Value: 1 + r.IntN(6)},
		}})
		attributes = append(attributes, bson.E{Key: "hot_potato_count", Value: r.IntN(16)})
	}
	if r.IntN(80) == 0 {
		attributes = append(attributes, bson.E{Key: "originTag", Value: "ITEM_MENU"})
	}
	switch kind.id {
	case "NEW_YEAR_CAKE":
		attributes = append(attributes, bson.E{Key: "new_years_cake", Value: r.IntN(400)})
		if r.IntN(2) == 0 {
			attributes = append(attributes, bson.E{Key: "edition", Value: r.IntN(20_000)})
		}
	case "CAKE_SOUL":
		attributes = append(attributes, bson.E{Key: "cake_owner", Value: "§b[MVP§c+§b] Player" + hexID(r)[:4]})
	case "GOD_POTION_2":
		attributes = append(attributes, bson.E{Key: "petInfo", Value: `{"type":"BEE","active":false,"exp":1234.5,"tier":"LEGENDARY","hideInfo":false,"candyUsed":0}`})
	}
	display := nbt.Compound{{Key: "Lore", Value: lore}, {Key: "Name", Value: "§6" + kind.name}}
	if kind.id == "TEST_HELMET" || kind.id == "VELVET_TOP_HAT" {
		// Most leather armor keeps its default color, 0x010203 for
		// TEST_HELMET in the test catalog.
		color := 0x010203
		if r.IntN(5) == 0 {
			colors := []int{0x000000, 0xFFFFFF, 0x1F0030, 0x330066, r.IntN(0x1000000)}
			color = colors[r.IntN(len(colors))]
		}
		display = append(display, bson.E{Key: "color", Value: color})
	}
	damage := 0
	if kind.id == "CAKE_SOUL" {
		damage = r.IntN(16)
	}
	return nbt.Compound{
		{Key: "id", Value: short(397)},
		{Key: "Count", Value: tinyInt(1)},
		{Key: "tag", Value: nbt.Compound{
			{Key: "Unbreakable", Value: tinyInt(1)},
			{Key: "HideFlags", Value: 254},
			{Key: "display", Value: display},
			{Key: "ExtraAttributes", Value: attributes},
		}},
		{Key: "Damage", Value: short(damage)},
	}
}

// benchAuction is one auction record as the API sends it.
type benchAuction struct {
	UUID             string   `json:"uuid"`
	Auctioneer       string   `json:"auctioneer"`
	ProfileID        string   `json:"profile_id"`
	Coop             []string `json:"coop"`
	Start            int64    `json:"start"`
	End              int64    `json:"end"`
	ItemName         string   `json:"item_name"`
	ItemLore         string   `json:"item_lore"`
	Extra            string   `json:"extra"`
	Categories       []string `json:"categories"`
	Category         string   `json:"category"`
	Tier             string   `json:"tier"`
	StartingBid      int64    `json:"starting_bid"`
	ItemBytes        string   `json:"item_bytes"`
	Claimed          bool     `json:"claimed"`
	ClaimedBidders   []string `json:"claimed_bidders"`
	HighestBidAmount int64    `json:"highest_bid_amount"`
	LastUpdated      int64    `json:"last_updated"`
	Bin              bool     `json:"bin"`
	Bids             []any    `json:"bids"`
	ItemUUID         string   `json:"item_uuid"`
}

// benchPage returns a page of n auctions that started over the minute
// before lastUpdated, newest first. A few in ten have a later bid.
func benchPage(n int, lastUpdated int64) []byte {
	r := rand.New(rand.NewPCG(7, 11))
	total := 0
	for _, kind := range benchKinds {
		total += kind.weight
	}
	auctions := make([]benchAuction, n)
	for i := range auctions {
		pick := r.IntN(total)
		kind := benchKinds[0]
		for _, candidate := range benchKinds {
			if pick < candidate.weight {
				kind = candidate
				break
			}
			pick -= candidate.weight
		}
		uuid, itemUUID := hexID(r), hexID(r)
		seller := hexID(r)
		if r.IntN(50) == 0 {
			seller = benchPOI
		}
		start := lastUpdated - int64(i)*60_000/int64(n) - int64(r.IntN(50))
		if i >= n/2 {
			// The older half of the page started before the cursor.
			start -= 60_000
		}
		item := benchItem(r, kind, itemUUID)
		lore := []string{}
		display, _ := item[2].Value.(nbt.Compound).Child("display")
		lines, _ := display.Get("Lore")
		for _, line := range lines.(nbt.List) {
			lore = append(lore, line.(string))
		}
		auction := benchAuction{
			UUID: uuid, Auctioneer: seller, ProfileID: hexID(r), Coop: []string{seller},
			Start: start, End: start + 86_400_000, ItemName: kind.name, ItemLore: strings.Join(lore, "\n"),
			Extra: kind.name + " " + strings.ToLower(kind.id), Categories: []string{kind.category}, Category: kind.category,
			Tier: kind.tier, StartingBid: int64(1 + r.IntN(2_000_000_000)), ItemBytes: encodeItem(item),
			ClaimedBidders: []string{}, LastUpdated: start, Bin: r.IntN(5) != 0, Bids: []any{}, ItemUUID: itemUUID,
		}
		if !auction.Bin && r.IntN(3) == 0 {
			auction.LastUpdated = lastUpdated - int64(r.IntN(20_000))
			auction.HighestBidAmount = auction.StartingBid + 1000
		}
		auctions[i] = auction
	}
	page := struct {
		Success       bool           `json:"success"`
		Page          int            `json:"page"`
		TotalPages    int            `json:"totalPages"`
		TotalAuctions int            `json:"totalAuctions"`
		LastUpdated   int64          `json:"lastUpdated"`
		Auctions      []benchAuction `json:"auctions"`
	}{true, 0, 1, n, lastUpdated, auctions}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(page); err != nil {
		panic(err)
	}
	return out.Bytes()
}

// benchUpdated and benchCursor set the page time and the scan cursor of the
// end-to-end test: the cursor is 30 seconds before the snapshot.
const (
	benchUpdated int64 = 1_765_400_000_000
	benchCursor  int64 = benchUpdated - 30_000
	benchSize    int   = 1000
)

// TestWriteBenchPage writes the end-to-end page for testdata/gen_e2e.py. It
// runs only when AUCTION_BENCH_PAGE names the output file.
func TestWriteBenchPage(t *testing.T) {
	path := os.Getenv("AUCTION_BENCH_PAGE")
	if path == "" {
		t.Skip("set AUCTION_BENCH_PAGE to write the page")
	}
	if err := os.WriteFile(path, benchPage(benchSize, benchUpdated), 0o644); err != nil {
		t.Fatal(err)
	}
}
