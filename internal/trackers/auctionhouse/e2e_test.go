package auctionhouse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

// pageBytes serves one page of JSON text as page 0, parsing it on each
// read as the HTTP source does.
type pageBytes []byte

func (p pageBytes) Active(_ context.Context, number int) (*Page, error) {
	if number != 0 {
		return nil, fmt.Errorf("the scan read page %d", number)
	}
	return ParsePage(p)
}

func (p pageBytes) Ended(context.Context) (*Page, error) {
	return nil, errors.New("the ended scan is not part of this test")
}

// newPageFixture returns a fixture that scans data with the real NBT
// decoder, at the cursor testdata/gen_e2e.py used.
func newPageFixture(t testing.TB, data []byte) *fixture {
	t.Helper()
	f := newFixture(t, fixtureOptions{})
	f.tracker.source = pageBytes(data)
	f.tracker.decode = nbt.DecodeSingle
	f.poi[benchPOI] = true
	f.setCursors(benchCursor, 0)
	return f
}

// writePythonJSON writes value as Python's json.dumps(value,
// separators=(",", ":")) does, with ASCII escapes and keys in order.
func writePythonJSON(out *strings.Builder, value any) error {
	switch v := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case int:
		out.WriteString(strconv.Itoa(v))
	case int64:
		out.WriteString(strconv.FormatInt(v, 10))
	case uint64:
		out.WriteString(strconv.FormatUint(v, 10))
	case float64:
		switch {
		case math.IsNaN(v):
			out.WriteString("NaN")
		case math.IsInf(v, 1):
			out.WriteString("Infinity")
		case math.IsInf(v, -1):
			out.WriteString("-Infinity")
		default:
			out.WriteString(pyRepr(v))
		}
	case string:
		writePythonString(out, v)
	case bson.D:
		return writePythonObject(out, v)
	case nbt.Compound:
		return writePythonObject(out, bson.D(v))
	case bson.A:
		return writePythonArray(out, v)
	case nbt.List:
		return writePythonArray(out, v)
	case []any:
		return writePythonArray(out, v)
	case []int:
		items := make([]any, len(v))
		for i, n := range v {
			items[i] = n
		}
		return writePythonArray(out, items)
	default:
		return fmt.Errorf("no JSON form for %T", value)
	}
	return nil
}

func writePythonObject(out *strings.Builder, doc bson.D) error {
	out.WriteByte('{')
	for i, entry := range doc {
		if i > 0 {
			out.WriteByte(',')
		}
		writePythonString(out, entry.Key)
		out.WriteByte(':')
		if err := writePythonJSON(out, entry.Value); err != nil {
			return err
		}
	}
	out.WriteByte('}')
	return nil
}

func writePythonArray(out *strings.Builder, items []any) error {
	out.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			out.WriteByte(',')
		}
		if err := writePythonJSON(out, item); err != nil {
			return err
		}
	}
	out.WriteByte(']')
	return nil
}

func writePythonString(out *strings.Builder, text string) {
	out.WriteByte('"')
	for _, r := range text {
		switch {
		case r == '"':
			out.WriteString(`\"`)
		case r == '\\':
			out.WriteString(`\\`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\b':
			out.WriteString(`\b`)
		case r == '\f':
			out.WriteString(`\f`)
		case r >= ' ' && r <= '~':
			out.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(out, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			fmt.Fprintf(out, `\u%04x`, r)
		}
	}
	out.WriteByte('"')
}

func pythonDigest(t testing.TB, value any) string {
	t.Helper()
	var out strings.Builder
	if err := writePythonJSON(&out, value); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(out.String()))
	return hex.EncodeToString(sum[:])
}

func TestPythonDigestMatchesJSONDumps(t *testing.T) {
	// The expected texts are json.dumps(value, separators=(",", ":")) from
	// Python 3.14. \x5c is a backslash, as Python escapes non-ASCII text.
	cases := []struct {
		value any
		text  string
	}{
		{bson.D{{Key: "a", Value: 1}, {Key: "b", Value: bson.A{true, nil, 1.5}}}, `{"a":1,"b":[true,null,1.5]}`},
		{"§c\"x\"\n\x7f😀", "\"\x5cu00a7c\x5c\"x\x5c\"\x5cn\x5cu007f\x5cud83d\x5cude00\""},
		{bson.A{1e16, 100000.0, math.NaN(), math.Inf(-1)}, `[1e+16,100000.0,NaN,-Infinity]`},
	}
	for _, c := range cases {
		var out strings.Builder
		if err := writePythonJSON(&out, c.value); err != nil {
			t.Fatal(err)
		}
		if out.String() != c.text {
			t.Errorf("got %s, want %s", out.String(), c.text)
		}
	}
}

// TestScanMatchesPythonOnRealisticPage scans the page from benchPage with
// the real NBT decoder and compares the saved alerts, the queued uploads
// and the warnings with testdata/e2e.json from the Python tracker.
func TestScanMatchesPythonOnRealisticPage(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("testdata", "e2e.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := mustJSON(t, string(text)).(bson.D)
	data := benchPage(benchSize, benchUpdated)
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != get(want, "page_sha256") {
		t.Fatal("benchPage no longer writes the page in testdata/e2e.json; regenerate it with testdata/gen_e2e.py from commit 3e9309f")
	}
	if get(want, "cursor") != int(benchCursor) {
		t.Fatalf("testdata/e2e.json used cursor %v, want %d", get(want, "cursor"), benchCursor)
	}
	f := newPageFixture(t, data)
	ctx := context.Background()
	if _, err := f.tracker.scanActive(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.tracker.Cursors(); got != benchUpdated {
		t.Errorf("active cursor = %d, want %d", got, benchUpdated)
	}

	due, err := f.db.DueAlerts(ctx, math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	// Python has no Current Bid field, so its text comes from the page.
	page, err := ParsePage(data)
	if err != nil {
		t.Fatal(err)
	}
	shownBids := map[string]string{}
	for _, record := range page.auctions {
		fields, err := record.bidFields()
		if err != nil {
			t.Fatal(err)
		}
		if bid, ok := auctionBid(fields); ok {
			shownBids[bid.AuctionID] = "No bids"
			if bid.Bid > 0 {
				// The recorded page does not say who made the bids.
				shownBids[bid.AuctionID] = embeds.CurrentBid(bid.Bid, "", 0)
			}
		}
	}
	wantAlerts := get(want, "alerts").(bson.A)
	if len(due) != len(wantAlerts) {
		t.Fatalf("saved %d alerts, Python saved %d", len(due), len(wantAlerts))
	}
	for i, alert := range due {
		expected := wantAlerts[i].(bson.D)
		if channel := int64(get(expected, "channel_id").(int)); alert.ChannelID != channel {
			t.Errorf("alert %d channel = %d, want %d", i, alert.ChannelID, channel)
		}
		thread, _ := get(expected, "thread_id").(int)
		if alert.ThreadID != int64(thread) {
			t.Errorf("alert %d thread = %d, want %d", i, alert.ThreadID, thread)
		}
		content := get(expected, "content")
		if (alert.Content == nil) != (content == nil) || (alert.Content != nil && *alert.Content != content) {
			t.Errorf("alert %d content = %v, want %v", i, alert.Content, content)
		}
		embeds := get(expected, "embeds").(bson.A)
		if len(alert.Embeds) != len(embeds) {
			t.Fatalf("alert %d has %d embeds, want %d", i, len(alert.Embeds), len(embeds))
		}
		for j, embed := range alert.Embeds {
			var bid string
			if alert.Auction != nil {
				bid = shownBids[alert.Auction.AuctionID]
			}
			got, wantEmbed := takeCurrentBid(t, embedJSON(t, embed), bid), pythonEmbed(embeds[j])
			if !deepEqual(got, wantEmbed) {
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(wantEmbed)
				t.Errorf("alert %d embed %d\n got: %s\nwant: %s", i, j, gotJSON, wantJSON)
			}
		}
	}

	uploads := get(want, "uploads").(bson.A)
	if len(f.active.docs) != len(uploads) {
		t.Fatalf("queued %d uploads, Python queued %d", len(f.active.docs), len(uploads))
	}
	for i, doc := range f.active.docs {
		pair := uploads[i].(bson.A)
		id, _ := lookup(doc, "_id")
		if id != pair[0] {
			t.Errorf("upload %d id = %v, want %v", i, id, pair[0])
			continue
		}
		if got := pythonDigest(t, doc); got != pair[1] {
			t.Errorf("upload %d (%v) differs from the Python document", i, id)
		}
		if _, err := bson.Marshal(doc); err != nil {
			t.Errorf("upload %d does not encode: %v", i, err)
		}
	}
	if logs := get(want, "logs").(bson.A); len(logs) != 0 || len(f.logs.Lines(slog.LevelWarn)) != 0 {
		t.Errorf("warnings = %v, Python logged %v", f.logs.Messages(slog.LevelWarn), logs)
	}
}

// BenchmarkScan times one active scan of the benchPage page, from parsing
// the JSON text to saving the alerts with the cursor: the work
// testdata/gen_e2e.py times for Python. "cold" decodes every item; "warm"
// rescans auctions whose items the cache already holds, as a scan does for
// auctions that only got a new bid.
func BenchmarkScan(b *testing.B) {
	data := benchPage(benchSize, benchUpdated)
	ctx := context.Background()
	for _, name := range []string{"cold", "warm"} {
		b.Run(name, func(b *testing.B) {
			f := newPageFixture(b, data)
			if _, err := f.tracker.scanActive(ctx); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				f.setCursors(benchCursor, 0)
				f.active.mu.Lock()
				f.active.docs = nil
				f.active.mu.Unlock()
				if name == "cold" {
					f.tracker.items = newItemCache(DefaultItemCacheSize)
				}
				b.StartTimer()
				if _, err := f.tracker.scanActive(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkParsePage times reading the page and skimming each auction's
// scan fields.
func BenchmarkParsePage(b *testing.B) {
	data := benchPage(benchSize, benchUpdated)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParsePage(data); err != nil {
			b.Fatal(err)
		}
	}
}
