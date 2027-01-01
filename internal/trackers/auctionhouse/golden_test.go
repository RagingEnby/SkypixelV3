package auctionhouse

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// golden is testdata/golden.json, written by testdata/gen_golden.py from the
// Python tracker, with Go expectations for Seymour styling and cheap Soul pings.
type golden struct {
	doc bson.D
}

func loadGolden(t testing.TB) golden {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	return golden{doc: mustJSON(t, string(data)).(bson.D)}
}

func (g golden) section(name string) any { return get(g.doc, name) }

// alertCase is one process_auction run recorded from Python.
type alertCase struct {
	name     string
	auction  bson.D
	item     nbt.Compound
	player   any
	rankname any
	poi      bson.A
	isNew    bool
	alerts   bson.A
	uploads  bson.A
	logs     bson.A
}

func (g golden) cases(t testing.TB) []alertCase {
	t.Helper()
	var out []alertCase
	for _, entry := range g.section("cases").(bson.D) {
		spec := entry.Value.(bson.D)
		item, _ := toNBT(get(spec, "item")).(nbt.Compound)
		out = append(out, alertCase{
			name:     entry.Key,
			auction:  get(spec, "auction").(bson.D),
			item:     item,
			player:   get(spec, "player"),
			rankname: get(spec, "rankname"),
			poi:      get(spec, "poi").(bson.A),
			isNew:    get(spec, "new").(bool),
			alerts:   get(spec, "alerts").(bson.A),
			uploads:  get(spec, "uploads").(bson.A),
			logs:     get(spec, "logs").(bson.A),
		})
	}
	return out
}

// run processes the case's auction as Python's process_auction did and
// returns the alerts.
func (c alertCase) run(t *testing.T) (*fixture, []store.Alert) {
	t.Helper()
	f := newFixture(t, fixtureOptions{})
	if name, ok := c.player.(string); ok {
		f.players.name = name
	} else {
		f.players.err = errors.New("no player")
	}
	if rankname, ok := c.rankname.(string); ok {
		f.ranks.rankname = rankname
	} else {
		f.ranks.err = errors.New("no rank")
	}
	for _, uuid := range c.poi {
		f.poi[uuid.(string)] = true
	}
	alerts, err := f.tracker.processActive(context.Background(),
		[]*auction{newAuction(c.auction)}, []decodedItem{{item: c.item, ok: true}}, []bool{c.isNew})
	if err != nil {
		t.Fatal(err)
	}
	return f, alerts
}

// pythonEmbed returns a Python embed dict as Go writes it. disnake writes a
// color of 0, which discordgo leaves out; Discord shows both the same way. Go
// names Python's Created At field Creation Date, and shows only the relative
// time in it. Item images come from RagingEnbyAPI instead of SkyCrypt.
func pythonEmbed(embed any) any {
	out := unordered(embed).(map[string]any)
	fields, _ := out["fields"].([]any)
	for _, value := range fields {
		field := value.(map[string]any)
		if field["name"] == "Created At" {
			field["name"] = "Creation Date"
			_, field["value"], _ = strings.Cut(field["value"].(string), "\n-# ")
		}
	}
	if thumbnail, ok := out["thumbnail"].(map[string]any); ok {
		if itemID, ok := strings.CutPrefix(thumbnail["url"].(string), "https://sky.shiiyu.moe/api/item/"); ok {
			thumbnail["url"] = "https://api.ragingenby.dev/render/skyblock/" + itemID + ".webp"
		}
	}
	if color, ok := out["color"]; ok && color == 0 {
		delete(out, "color")
	}
	return out
}

func levelName(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return "ERROR"
	case level >= slog.LevelWarn:
		return "WARNING"
	}
	return "INFO"
}

func TestAlertsMatchPython(t *testing.T) {
	for _, c := range loadGolden(t).cases(t) {
		t.Run(c.name, func(t *testing.T) {
			f, alerts := c.run(t)
			if len(alerts) != len(c.alerts) {
				t.Fatalf("got %d alerts, Python sent %d", len(alerts), len(c.alerts))
			}
			for i, alert := range alerts {
				want := c.alerts[i].(bson.D)
				if got := int64(get(want, "channel_id").(int)); alert.ChannelID != got {
					t.Errorf("alert %d channel = %d, want %d", i, alert.ChannelID, got)
				}
				thread, _ := get(want, "thread_id").(int)
				if alert.ThreadID != int64(thread) {
					t.Errorf("alert %d thread = %d, want %d", i, alert.ThreadID, thread)
				}
				content := get(want, "content")
				switch {
				case content == nil && alert.Content != nil:
					t.Errorf("alert %d content = %q, want None", i, *alert.Content)
				case content != nil && (alert.Content == nil || *alert.Content != content):
					t.Errorf("alert %d content = %v, want %q", i, alert.Content, content)
				}
				wantEmbeds := get(want, "embeds").(bson.A)
				if len(alert.Embeds) != len(wantEmbeds) {
					t.Fatalf("alert %d has %d embeds, want %d", i, len(alert.Embeds), len(wantEmbeds))
				}
				for j, embed := range alert.Embeds {
					// No recorded auction has a bid.
					got, expected := takeCurrentBid(t, embedJSON(t, embed), "No bids"), pythonEmbed(wantEmbeds[j])
					if !deepEqual(got, expected) {
						gotJSON, _ := json.Marshal(got)
						wantJSON, _ := json.Marshal(expected)
						t.Errorf("alert %d embed %d\n got: %s\nwant: %s", i, j, gotJSON, wantJSON)
					}
				}
			}
			if len(f.active.docs) != len(c.uploads) {
				t.Fatalf("queued %d uploads, Python queued %d", len(f.active.docs), len(c.uploads))
			}
			for i, doc := range f.active.docs {
				if got := jsonModel(doc); !deepEqual(got, c.uploads[i]) {
					t.Errorf("upload %d\n got: %v\nwant: %v", i, got, c.uploads[i])
				}
				// The document must encode as BSON, as PyMongo encoded it.
				if _, err := bson.Marshal(doc); err != nil {
					t.Errorf("upload %d does not encode: %v", i, err)
				}
			}
			var gotLogs, wantLogs []string
			for _, line := range f.logs.Lines(slog.LevelWarn) {
				gotLogs = append(gotLogs, levelName(line.Level)+" "+line.Message)
			}
			for _, line := range c.logs {
				pair := line.(bson.A)
				wantLogs = append(wantLogs, pair[0].(string)+" "+pair[1].(string))
			}
			// Alerts build at once, so their warnings come in any order.
			sort.Strings(gotLogs)
			sort.Strings(wantLogs)
			if !slices.Equal(gotLogs, wantLogs) {
				t.Errorf("logs\n got: %q\nwant: %q", gotLogs, wantLogs)
			}
		})
	}
}

// fixtureAlert is one alert as tests/fixtures/auction_alerts.json records
// it: the destination, the content, and the make_alert options the rule
// passed.
func fixtureAlert(alert store.Alert, embed any) map[string]any {
	kwargs := map[string]any{"embed": embed}
	if alert.ThreadID != 0 {
		kwargs["thread_id"] = int(alert.ThreadID)
	}
	var content any
	if alert.Content != nil {
		content = *alert.Content
	}
	return map[string]any{"channel_id": int(alert.ChannelID), "content": content, "kwargs": kwargs}
}

func sortedByJSON(t *testing.T, values []any) []any {
	t.Helper()
	keys := make([]string, len(values))
	for i, value := range values {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = string(data)
	}
	indexes := make([]int, len(values))
	for i := range indexes {
		indexes[i] = i
	}
	sort.Slice(indexes, func(a, b int) bool { return keys[indexes[a]] < keys[indexes[b]] })
	out := make([]any, len(values))
	for i, index := range indexes {
		out[i] = values[index]
	}
	return out
}

// TestEachAlertSendsTheRecordedEmbedAndDestination ports
// test_each_alert_sends_the_recorded_embed_and_destination: each rule's
// alerts match the output recorded in tests/fixtures/auction_alerts.json.
func TestEachAlertSendsTheRecordedEmbedAndDestination(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "tests", "fixtures", "auction_alerts.json"))
	if err != nil {
		t.Fatal(err)
	}
	expected := mustJSON(t, string(data)).(bson.D)
	g := loadGolden(t)
	names := map[string]alertCase{}
	for _, c := range g.cases(t) {
		names[c.name] = c
	}
	var fixtureNames []string
	for _, name := range g.section("fixture_cases").(bson.A) {
		fixtureNames = append(fixtureNames, name.(string))
	}
	var recorded []string
	for _, entry := range expected {
		recorded = append(recorded, entry.Key)
	}
	sort.Strings(fixtureNames)
	sort.Strings(recorded)
	if !slices.Equal(fixtureNames, recorded) {
		t.Fatalf("fixture cases %v, golden cases %v", recorded, fixtureNames)
	}
	for _, entry := range expected {
		t.Run(entry.Key, func(t *testing.T) {
			want := entry.Value.(bson.A)
			if len(want) == 0 {
				t.Fatal("the fixture records no alerts")
			}
			_, alerts := names[entry.Key].run(t)
			var got, wantAlerts []any
			for _, alert := range alerts {
				if len(alert.Embeds) != 1 {
					t.Fatalf("alert has %d embeds, want 1", len(alert.Embeds))
				}
				got = append(got, fixtureAlert(alert, takeCurrentBid(t, embedJSON(t, alert.Embeds[0]), "No bids")))
			}
			for _, sent := range want {
				recorded := unordered(sent).(map[string]any)
				// Go lowered cheapSoulPrice to 2.5M. The frozen Python fixture still uses 5M.
				if entry.Key == "cake_soul_cheap_red" {
					recorded["content"] = "<@&1366215277834014721>"
				}
				kwargs := recorded["kwargs"].(map[string]any)
				embed := pythonEmbed(get(get(sent.(bson.D), "kwargs").(bson.D), "embed")).(map[string]any)
				// The Go Seymour alert attaches the comparison graphic.
				if entry.Key == "seymour" {
					delete(embed, "description")
					delete(embed, "thumbnail")
					// The comparison graphic includes the hex code.
					embed["fields"] = embed["fields"].([]any)[:1]
					embed["image"] = map[string]any{"url": "attachment://matches.png"}
				}
				kwargs["embed"] = embed
				wantAlerts = append(wantAlerts, recorded)
			}
			got, wantAlerts = sortedByJSON(t, got), sortedByJSON(t, wantAlerts)
			if !deepEqual(got, wantAlerts) {
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(wantAlerts)
				t.Errorf("\n got: %s\nwant: %s", gotJSON, wantJSON)
			}
		})
	}
}

func TestParsePageMatchesPython(t *testing.T) {
	for _, entry := range loadGolden(t).section("pages").(bson.A) {
		pair := entry.(bson.A)
		text, want := pair[0].(string), pair[1].(bson.D)
		t.Run(text, func(t *testing.T) {
			page, err := ParsePage([]byte(text))
			if message, failed := get(want, "error").(string); failed {
				if err == nil {
					t.Fatalf("ParsePage accepted it; Python raised %q", message)
				}
				var dataErr *DataError
				isData := errors.As(err, &dataErr)
				if message == "json" {
					if isData {
						t.Errorf("got %v, want a JSON syntax error", err)
					}
				} else if !isData || dataErr.Message != message {
					t.Errorf("got %v, want %q", err, message)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			updated := get(want, "lastUpdated")
			if flag, ok := updated.(bool); ok {
				updated = 0
				if flag {
					updated = 1
				}
			}
			if page.LastUpdated != int64(updated.(int)) {
				t.Errorf("lastUpdated = %d, want %v", page.LastUpdated, updated)
			}
			total, hasTotal := get(want, "totalPages").(int)
			if page.HasTotalPages != hasTotal || page.TotalPages != int64(total) {
				t.Errorf("totalPages = %d (%v), want %v", page.TotalPages, page.HasTotalPages, get(want, "totalPages"))
			}
			if page.Len() != get(want, "count").(int) {
				t.Errorf("count = %d, want %v", page.Len(), get(want, "count"))
			}
		})
	}
}

func TestPythonTextMatchesPython(t *testing.T) {
	for _, entry := range loadGolden(t).section("values").(bson.A) {
		values := entry.(bson.A)
		if got := pyStr(values[0]); got != values[1] {
			t.Errorf("str(%v) = %q, want %q", values[0], got, values[1])
		}
		if got := pyRepr(values[0]); got != values[2] {
			t.Errorf("repr(%v) = %q, want %q", values[0], got, values[2])
		}
	}
}

func TestFloorDivisionMatchesPython(t *testing.T) {
	for _, entry := range loadGolden(t).section("floor_div").(bson.A) {
		pair := entry.(bson.A)
		n, _ := toNumber(pair[0])
		if got := n.floorDiv1000().String(); got != pair[1] {
			t.Errorf("%v // 1000 = %s, want %s", pair[0], got, pair[1])
		}
	}
}

func TestNumerizeMatchesPython(t *testing.T) {
	for _, entry := range loadGolden(t).section("numerize").(bson.A) {
		pair := entry.(bson.A)
		n, _ := toNumber(pair[0])
		got, err := n.numerize()
		want := pair[1].(bson.D)
		if text, ok := get(want, "text").(string); ok {
			if err != nil || got != text {
				t.Errorf("numerize(%v) = %q, %v, want %q", pair[0], got, err, text)
			}
		} else if err == nil {
			t.Errorf("numerize(%v) = %q, want Python's %v", pair[0], got, get(want, "error"))
		}
	}
}

func TestTitleMatchesPython(t *testing.T) {
	for _, entry := range loadGolden(t).section("titles").(bson.A) {
		pair := entry.(bson.A)
		if got := pyTitle(pair[0].(string)); got != pair[1] {
			t.Errorf("%q.title() = %q, want %q", pair[0], got, pair[1])
		}
	}
}
