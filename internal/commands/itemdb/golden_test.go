package itemdb

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// The golden file holds what the Python code built for the same inputs. See
// testdata/gen_golden.py.

type goldenReply struct {
	ErrorTitle string            `json:"error_title"`
	Ephemeral  bool              `json:"ephemeral"`
	Embeds     []json.RawMessage `json:"embeds"`
	Components json.RawMessage   `json:"components"`
}

type goldenFile struct {
	Catalog json.RawMessage   `json:"catalog"`
	Players map[string]string `json:"players"`
	Embeds  []struct {
		BSON       string          `json:"bson"`
		FailLookup bool            `json:"fail_lookup"`
		Embed      json.RawMessage `json:"embed"`
		EmbedError string          `json:"embed_error"`
		View       json.RawMessage `json:"view"`
		ViewError  string          `json:"view_error"`
		Lore       struct {
			Embed     json.RawMessage `json:"embed"`
			Ephemeral bool            `json:"ephemeral"`
			Error     string          `json:"error"`
		} `json:"lore"`
	} `json:"embeds"`
	Searches []struct {
		Command     string         `json:"command"`
		Options     map[string]any `json:"options"`
		Found       bool           `json:"found"`
		Logs        []string       `json:"logs"`
		Reply       goldenReply    `json:"reply"`
		SearchCalls int            `json:"search_calls"`
	} `json:"searches"`
	Owner []struct {
		Query       string      `json:"query"`
		Logs        []string    `json:"logs"`
		Reply       goldenReply `json:"reply"`
		Error       *string     `json:"error"`
		SearchCalls int         `json:"search_calls"`
	} `json:"owner"`
	Autocomplete []struct {
		Text    string      `json:"text"`
		Choices [][2]string `json:"choices"`
		Find    *string     `json:"find"`
	} `json:"autocomplete"`
	Souls []struct {
		Options      map[string]any `json:"options"`
		Results      [][2]any       `json:"results"`
		Docs         []string       `json:"docs"`
		Query        map[string]any `json:"query"`
		Logs         []string       `json:"logs"`
		Reply        goldenReply    `json:"reply"`
		FindOneCalls int            `json:"find_one_calls"`
		Sorts        []any          `json:"sorts"`
		Pages        []struct {
			Move       int               `json:"move"`
			Embeds     []json.RawMessage `json:"embeds"`
			Components json.RawMessage   `json:"components"`
			Index      int               `json:"index"`
			Count      int               `json:"count"`
		} `json:"pages"`
	} `json:"souls"`
}

func loadGolden(t *testing.T) *goldenFile {
	t.Helper()
	file, err := os.Open("testdata/golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	var golden goldenFile
	if err := json.NewDecoder(reader).Decode(&golden); err != nil {
		t.Fatal(err)
	}
	return &golden
}

func (g *goldenFile) cog(t *testing.T, db *fakeDB, failLookup bool) *testCog {
	t.Helper()
	cat := testCatalog(t, `{"items": `+string(g.Catalog)+`}`)
	players := fakePlayers{names: g.Players}
	if failLookup {
		players.err = errors.New("player api down")
	}
	return newTestCog(t, db, players, cat)
}

func decodeDoc(t *testing.T, encoded string) types.Document {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var doc types.Document
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func isCreditFooter(text string) bool {
	return slices.Contains(constants.CreditFooters[:], text)
}

// sameEmbed compares an embed with the Python embed's to_dict. Both go
// through discordgo's JSON form. A random credit footer counts as equal to
// any other credit footer. Item images come from RagingEnbyAPI instead of
// the SkyCrypt URLs Python used.
func sameEmbed(t *testing.T, label string, got *discordgo.MessageEmbed, wantRaw json.RawMessage) {
	t.Helper()
	var want discordgo.MessageEmbed
	if err := json.Unmarshal(wantRaw, &want); err != nil {
		t.Fatal(err)
	}
	if want.Thumbnail != nil {
		if itemID, ok := strings.CutPrefix(want.Thumbnail.URL, "https://sky.shiiyu.moe/api/item/"); ok {
			want.Thumbnail.URL = "https://api.ragingenby.dev/render/skyblock/" + itemID + ".webp"
		}
	}
	clone := *got
	if want.Footer != nil && got.Footer != nil && isCreditFooter(want.Footer.Text) && isCreditFooter(got.Footer.Text) {
		footer := *got.Footer
		footer.Text = want.Footer.Text
		clone.Footer = &footer
	}
	gotJSON, _ := json.Marshal(&clone)
	wantJSON, _ := json.Marshal(&want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s: embed differs\n got %s\nwant %s", label, gotJSON, wantJSON)
	}
}

// normalizeComponents removes what the two libraries write differently but
// Discord reads the same: disnake's "id": 0 and emoji "id": null, and
// discordgo's empty label. With dropIDs, random custom ids are removed.
func normalizeComponents(value any, dropIDs bool) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = normalizeComponents(item, dropIDs)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, item := range v {
			switch {
			case key == "id" && (item == nil || item == float64(0)):
				continue
			case key == "label" && item == "":
				continue
			case key == "custom_id" && dropIDs:
				continue
			}
			out[key] = normalizeComponents(item, dropIDs)
		}
		return out
	}
	return value
}

func sameComponents(t *testing.T, label string, got []discordgo.MessageComponent, wantRaw json.RawMessage, dropIDs bool) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(gotJSON, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wantRaw, &wantValue); err != nil {
		t.Fatal(err)
	}
	gotValue, wantValue = normalizeComponents(gotValue, dropIDs), normalizeComponents(wantValue, dropIDs)
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("%s: components differ\n got %s\nwant %s", label, gotJSON, wantRaw)
	}
}

// sameReply compares what the fake interaction got with the Python reply.
func sameReply(t *testing.T, label string, inter *fakeInter, want goldenReply, dropIDs bool) {
	t.Helper()
	switch {
	case want.ErrorTitle != "":
		if title := inter.errorTitle(t); title != want.ErrorTitle {
			t.Fatalf("%s: error %q, want %q", label, title, want.ErrorTitle)
		}
	case want.Embeds != nil:
		sent := inter.lastSend(t)
		if len(sent.Embeds) != len(want.Embeds) {
			t.Fatalf("%s: %d embeds, want %d", label, len(sent.Embeds), len(want.Embeds))
		}
		for i := range sent.Embeds {
			sameEmbed(t, fmt.Sprintf("%s embed %d", label, i), sent.Embeds[i], want.Embeds[i])
		}
		if want.Components == nil {
			if sent.View != nil {
				t.Fatalf("%s: sent a view", label)
			}
		} else {
			if sent.View == nil {
				t.Fatalf("%s: no view", label)
			}
			sameComponents(t, label, sent.View.Components(), want.Components, dropIDs)
		}
	default:
		if len(inter.sends) != 0 || len(inter.messages) != 0 {
			t.Fatalf("%s: sent a reply", label)
		}
	}
}

func TestGoldenItemEmbeds(t *testing.T) {
	golden := loadGolden(t)
	for i, test := range golden.Embeds {
		label := fmt.Sprintf("case %d", i)
		item := decodeDoc(t, test.BSON)
		cog := golden.cog(t, &fakeDB{getItem: func(string) (types.Document, error) { return item, nil }}, test.FailLookup)
		if test.EmbedError != "" {
			if _, err := cog.renderer.MakeItemEmbed(context.Background(), item); err == nil {
				t.Fatalf("%s: no error, Python raised %s", label, test.EmbedError)
			}
		} else {
			var wantFooter struct {
				Footer struct{ Text string } `json:"footer"`
			}
			if err := json.Unmarshal(test.Embed, &wantFooter); err != nil {
				t.Fatal(err)
			}
			// The credit footer is random and its length changes how
			// long embeds are cut, so build until it matches Python's.
			for try := 0; ; try++ {
				embed, err := cog.renderer.MakeItemEmbed(context.Background(), item)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				if embed.Footer.Text == wantFooter.Footer.Text {
					sameEmbed(t, label, embed, test.Embed)
					break
				}
				if try == 200 {
					t.Fatalf("%s: never got the footer %q", label, wantFooter.Footer.Text)
				}
			}
			if errorLines := cog.viewsLogs.Lines(slog.LevelError); test.FailLookup != (len(errorLines) > 0) {
				t.Fatalf("%s: error logs %+v", label, errorLines)
			}
		}

		view, err := MakeItemView(item)
		if test.ViewError != "" {
			if err == nil {
				t.Fatalf("%s: no view error, Python raised %s", label, test.ViewError)
			}
		} else {
			if err != nil {
				t.Fatalf("%s: view: %v", label, err)
			}
			sameComponents(t, label, view.Components(), test.View, false)
		}

		inter := &fakeInter{}
		err = cog.ViewLore(context.Background(), inter, "view_lore|x")
		if test.Lore.Error != "" {
			if err == nil {
				t.Fatalf("%s: no lore error, Python raised %s", label, test.Lore.Error)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: lore: %v", label, err)
		}
		sent := inter.lastSend(t)
		if sent.Ephemeral != test.Lore.Ephemeral || len(sent.Embeds) != 1 {
			t.Fatalf("%s: lore reply %+v", label, sent)
		}
		sameEmbed(t, label+" lore", sent.Embeds[0], test.Lore.Embed)
	}
}

// interactionOptions turns Python keyword arguments into Discord options.
func interactionOptions(options map[string]any) optionMap {
	out := optionMap{}
	for name, value := range options {
		option := &discordgo.ApplicationCommandInteractionDataOption{Name: name, Value: value}
		switch value.(type) {
		case string:
			option.Type = discordgo.ApplicationCommandOptionString
		case float64:
			option.Type = discordgo.ApplicationCommandOptionInteger
		}
		out[name] = option
	}
	return out
}

func TestGoldenSearchCommands(t *testing.T) {
	golden := loadGolden(t)
	result := decodeDoc(t, golden.Embeds[2].BSON)
	for i, test := range golden.Searches {
		label := fmt.Sprintf("search %d %s %v", i, test.Command, test.Options)
		db := &fakeDB{search: func(any, int) ([]types.Document, error) {
			if test.Found {
				return []types.Document{result}, nil
			}
			return nil, nil
		}}
		cog := golden.cog(t, db, false)
		inter := &fakeInter{}
		options := interactionOptions(test.Options)
		ctx := context.Background()
		var err error
		switch test.Command {
		case "clay-search":
			err = cog.ClaySearch(ctx, inter, giftSearchOptions(options))
		case "basket-search":
			err = cog.BasketSearch(ctx, inter, basketSearchOptions(options))
		case "elevator-search":
			err = cog.ElevatorSearch(ctx, inter, giftSearchOptions(options))
		case "memento-search":
			err = cog.MementoSearch(ctx, inter, mementoSearchOptions(options))
		case "racinghelm-search":
			err = cog.RacingHelmSearch(ctx, inter, racingHelmSearchOptions(options))
		case "spacehelm-search":
			err = cog.SpaceHelmSearch(ctx, inter, giftSearchOptions(options))
		default:
			t.Fatalf("unknown command %s", test.Command)
		}
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if logs := cog.logs.Messages(slog.LevelDebug); !slices.Equal(logs, test.Logs) {
			t.Fatalf("%s: logs\n got %q\nwant %q", label, logs, test.Logs)
		}
		if db.searchCount() != test.SearchCalls {
			t.Fatalf("%s: %d searches, want %d", label, db.searchCount(), test.SearchCalls)
		}
		sameReply(t, label, inter, test.Reply, false)
	}
}

func TestGoldenOwnerSearch(t *testing.T) {
	golden := loadGolden(t)
	for i, test := range golden.Owner {
		label := fmt.Sprintf("owner %d %q", i, test.Query)
		db := &fakeDB{}
		cog := golden.cog(t, db, false)
		inter := &fakeInter{}
		err := cog.Search(context.Background(), inter, test.Query)
		if logs := cog.logs.Messages(slog.LevelDebug); !slices.Equal(logs, test.Logs) {
			t.Fatalf("%s: logs\n got %q\nwant %q", label, logs, test.Logs)
		}
		parsed, parseErr := pyJSONLoads(test.Query)
		if parseErr == nil && hasBigInt(parsed) {
			// PyMongo raises OverflowError for these when it encodes the
			// query. The Python test mocked the search, so it got further.
			if !errors.Is(err, errBigInt) || db.searchCount() != 0 {
				t.Fatalf("%s: err %v, %d searches", label, err, db.searchCount())
			}
			continue
		}
		if err != nil || test.Error != nil {
			t.Fatalf("%s: err %v, Python %v", label, err, test.Error)
		}
		if db.searchCount() != test.SearchCalls {
			t.Fatalf("%s: %d searches, want %d", label, db.searchCount(), test.SearchCalls)
		}
		sameReply(t, label, inter, test.Reply, false)
	}
}

func TestGoldenMementoAutocomplete(t *testing.T) {
	golden := loadGolden(t)
	cog := golden.cog(t, &fakeDB{}, false)
	for _, test := range golden.Autocomplete {
		choices := cog.MementoChoices(test.Text)
		got := make([][2]string, len(choices))
		for i, choice := range choices {
			got[i] = [2]string{choice.Name, choice.Value.(string)}
		}
		want := slices.Clone(test.Choices)
		for i, choice := range want {
			// The recorded bot sent the last ID of a shared name. Python's
			// c0354c4 made it send the name, so the search finds them all.
			if choice[1] == "LONG_MEMENTO_2" {
				want[i][1] = choice[0]
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%q: choices\n got %q\nwant %q", test.Text, got, want)
		}
		found := cog.FindMementos(test.Text)
		if (len(found) > 0) != (test.Find != nil) || (len(found) > 0 && found[0] != *test.Find) {
			t.Fatalf("%q: find %q, want %v", test.Text, found, test.Find)
		}
	}
}

// queryValue turns a query into plain JSON values for comparison.
func queryValue(t *testing.T, query any) any {
	t.Helper()
	text, err := pyJSONDumps(query)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGoldenSoulSearch(t *testing.T) {
	golden := loadGolden(t)
	for i, test := range golden.Souls {
		label := fmt.Sprintf("souls %d", i)
		docs := make([]types.Document, len(test.Docs))
		for j, encoded := range test.Docs {
			docs[j] = decodeDoc(t, encoded)
		}
		results := make([]mongostore.SoulRank, len(test.Results))
		for j, result := range test.Results {
			results[j] = mongostore.SoulRank{Rank: result[0].(string), Count: int64(result[1].(float64))}
		}
		db := &fakeDB{
			searchSouls: func(any) ([]mongostore.SoulRank, error) {
				if len(results) == 0 {
					return nil, nil
				}
				return results, nil
			},
			findOne: func(any) (types.Document, error) {
				if len(docs) == 0 {
					return nil, nil
				}
				return docs[0], nil
			},
			find: func(_ any, opts mongostore.FindOptions) ([]types.Document, error) {
				if int(opts.Skip) >= len(docs) {
					return nil, nil
				}
				return docs[opts.Skip : opts.Skip+1], nil
			},
		}
		cog := golden.cog(t, db, false)
		opts := soulSearchOptions(interactionOptions(test.Options))
		if got := queryValue(t, SoulSearchQuery(opts)); !reflect.DeepEqual(got, test.Query) {
			t.Fatalf("%s: query\n got %v\nwant %v", label, got, test.Query)
		}
		var made *SoulSearchView
		cog.viewMade = func(view *SoulSearchView) {
			made = view
			t.Cleanup(view.Stop)
		}
		inter := &fakeInter{}
		if err := cog.SoulSearch(context.Background(), inter, opts); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if logs := cog.logs.Messages(slog.LevelDebug); !slices.Equal(logs, test.Logs) {
			t.Fatalf("%s: logs\n got %q\nwant %q", label, logs, test.Logs)
		}
		if len(db.findOnes) != test.FindOneCalls {
			t.Fatalf("%s: %d find_one calls, want %d", label, len(db.findOnes), test.FindOneCalls)
		}
		if len(test.Sorts) > 0 {
			pythonSort := []any{[]any{[]any{"extraAttributes.captured_date", float64(-1)}, []any{"_id", float64(1)}}}
			if !reflect.DeepEqual(test.Sorts, pythonSort) {
				t.Fatalf("%s: Python sorted by %v", label, test.Sorts)
			}
			if len(db.finds) == 0 || !reflect.DeepEqual(db.finds[0].Sort, soulSort) {
				t.Fatalf("%s: finds %+v", label, db.finds)
			}
		}
		sameReply(t, label, inter, test.Reply, true)
		if len(test.Pages) == 0 {
			continue
		}
		view := soulViewOf(t, made, inter.lastSend(t).View)
		for j, page := range test.Pages {
			press := &fakeInter{}
			step := 1
			if page.Move < 0 {
				step = -1
			}
			for range page.Move * step {
				if err := view.changeItem(context.Background(), press, step); err != nil {
					t.Fatalf("%s page %d: %v", label, j, err)
				}
			}
			edit := press.edits[len(press.edits)-1]
			if len(edit.Embeds) != len(page.Embeds) {
				t.Fatalf("%s page %d: %d embeds, want %d", label, j, len(edit.Embeds), len(page.Embeds))
			}
			for k := range edit.Embeds {
				sameEmbed(t, fmt.Sprintf("%s page %d embed %d", label, j, k), edit.Embeds[k], page.Embeds[k])
			}
			sameComponents(t, fmt.Sprintf("%s page %d", label, j), edit.View.Components(), page.Components, true)
			if view.Index() != page.Index || view.Count() != page.Count {
				t.Fatalf("%s page %d: index %d count %d, want %d %d", label, j, view.Index(), view.Count(), page.Index, page.Count)
			}
		}
	}
}

// soulViewOf returns the SoulSearchView that the command made, after
// checking that it is the view that was sent.
func soulViewOf(t *testing.T, made *SoulSearchView, sent *bot.View) *SoulSearchView {
	t.Helper()
	if made == nil || sent == nil || made.View != sent {
		t.Fatal("the soul search view was not sent")
	}
	return made
}
