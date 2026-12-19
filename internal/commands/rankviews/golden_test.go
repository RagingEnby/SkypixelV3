package rankviews

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
)

// golden.json is written by testdata/gen_golden.py from the Python command
// and view.
type golden struct {
	Commands []goldenCommand `json:"commands"`
	Lists    []goldenList    `json:"lists"`
	View     goldenView      `json:"view"`
}

type goldenCommand struct {
	Name  string      `json:"name"`
	Args  goldenArgs  `json:"args"`
	Reply goldenReply `json:"reply"`
	Saved any         `json:"saved"`
}

type goldenArgs struct {
	Player   string          `json:"player"`
	Rankname string          `json:"rankname"`
	Watch    json.RawMessage `json:"watch"`
	User     int64           `json:"user"`
	Owner    bool            `json:"owner"`
	Counts   json.RawMessage `json:"counts"`
}

type goldenReply struct {
	// Kind is "error" for an ephemeral initial response and "send" for
	// inter.send.
	Kind       string           `json:"kind"`
	Ephemeral  bool             `json:"ephemeral"`
	Embed      map[string]any   `json:"embed"`
	Pages      []map[string]any `json:"pages"`
	Components any              `json:"components"`
}

type goldenList struct {
	Rank    string          `json:"rank"`
	Players json.RawMessage `json:"players"`
	Reply   goldenReply     `json:"reply"`
}

type goldenView struct {
	Start struct {
		Embed      map[string]any `json:"embed"`
		Components any            `json:"components"`
	} `json:"start"`
	Steps []goldenStep `json:"steps"`
	Modal any          `json:"modal"`
}

type goldenStep struct {
	Action     string         `json:"action"`
	Text       *string        `json:"text"`
	Page       int            `json:"page"`
	Embed      map[string]any `json:"embed"`
	Components any            `json:"components"`
	Error      map[string]any `json:"error"`
	Ephemeral  bool           `json:"ephemeral"`
}

func loadGolden(t *testing.T) golden {
	t.Helper()
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var out golden
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// wire drops what differs between disnake's and the bot package's
// component JSON without changing what Discord shows: null values, the
// "id": 0 that disnake adds to each component, and random custom ids.
func wire(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, item := range typed {
			if item == nil {
				continue
			}
			if number, ok := item.(float64); ok && key == "id" && number == 0 {
				continue
			}
			if text, ok := item.(string); ok && key == "custom_id" && text != GotoPageInput {
				continue
			}
			out[key] = wire(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = wire(item)
		}
		return out
	}
	return value
}

func same(t *testing.T, name string, got, want any) {
	t.Helper()
	if reflect.DeepEqual(wire(got), wire(want)) {
		return
	}
	gotJSON, _ := json.MarshalIndent(got, "", " ")
	wantJSON, _ := json.MarshalIndent(want, "", " ")
	t.Errorf("%s differs\n got %s\nwant %s", name, gotJSON, wantJSON)
}

// compareReply checks what a command sent against the Python reply.
func compareReply(t *testing.T, name string, sent message, want goldenReply) {
	t.Helper()
	if sent.Kind != want.Kind || sent.Ephemeral != want.Ephemeral {
		t.Errorf("%s: sent a %q message (ephemeral %v), want %q (ephemeral %v)",
			name, sent.Kind, sent.Ephemeral, want.Kind, want.Ephemeral)
	}
	if len(sent.Embeds) != 1 {
		t.Fatalf("%s: sent %d embeds", name, len(sent.Embeds))
	}
	same(t, name+" embed", sent.Embeds[0], want.Embed)
	same(t, name+" components", sent.Components, want.Components)
}

func TestGoldenCommands(t *testing.T) {
	ctx := context.Background()
	for _, tc := range loadGolden(t).Commands {
		t.Run(tc.Name, func(t *testing.T) {
			e := newEnv(t)
			e.owner = tc.Args.Owner
			if tc.Args.Watch != nil {
				e.watch(t, string(tc.Args.Watch))
			}
			if tc.Args.Rankname != "" {
				body, err := json.Marshal(map[string]string{"rankname": tc.Args.Rankname})
				if err != nil {
					t.Fatal(err)
				}
				e.api.json("/hypixel/rank/"+tc.Args.Player, body)
			}
			if tc.Args.Counts != nil {
				e.api.json("/hypixel/ranks/counts", tc.Args.Counts)
			}
			if tc.Name != "watch not found" && tc.Name != "unwatch not found" {
				e.players.add(playerB())
			}
			user := tc.Args.User
			if user == 0 {
				user = 1
			}
			inter := newInter(t, user)
			var err error
			switch tc.Name {
			case "update ok", "update invalid", "update not found":
				err = e.cog.Update(ctx, inter, tc.Args.Player)
			case "watch not found", "watch already", "watch full", "watch added":
				err = e.cog.Watch(ctx, inter, tc.Args.Player)
			case "unwatch not found", "unwatch not watching", "unwatch not yours", "unwatch removed",
				"unwatch by owner", "unwatch legacy entry":
				err = e.cog.Unwatch(ctx, inter, tc.Args.Player)
			case "watchlist":
				err = e.cog.ShowWatchlist(ctx, inter)
			case "counts":
				err = e.cog.Counts(ctx, inter)
			default:
				t.Fatalf("no Go handler for golden case %q", tc.Name)
			}
			if err != nil {
				t.Fatal(err)
			}
			compareReply(t, tc.Name, inter.only(), tc.Reply)
			if tc.Saved != nil {
				same(t, "saved watchlist", e.saved(t), tc.Saved)
			}
		})
	}
}

// useSearchEmoji updates the Python golden fixture's middle button from 🔢 to
// 🔍 to match the Go bot's combined page-jump and search modal.
func useSearchEmoji(components any) {
	rows, ok := components.([]any)
	if !ok || len(rows) == 0 {
		return
	}
	buttons, ok := rows[0].(map[string]any)["components"].([]any)
	if !ok || len(buttons) < 2 {
		return
	}
	if emoji, ok := buttons[1].(map[string]any)["emoji"].(map[string]any); ok && emoji["name"] == "🔢" {
		emoji["name"] = "🔍"
	}
}

// addOxfordAnd updates the Python golden list's final page description to
// match Go's "and <last>" phrasing ("A and B" for two players, "..., and <last>"
// for three or more).
func addOxfordAnd(embed map[string]any, playerCount int) {
	if playerCount < 2 {
		return
	}
	desc, _ := embed["description"].(string)
	if idx := strings.LastIndex(desc, ", "); idx >= 0 {
		sep := ", and "
		if playerCount == 2 {
			sep = " and "
		}
		embed["description"] = desc[:idx] + sep + desc[idx+2:]
		return
	}
	embed["description"] = "and " + desc
}

func TestGoldenLists(t *testing.T) {
	ctx := context.Background()
	for _, tc := range loadGolden(t).Lists {
		t.Run(tc.Rank, func(t *testing.T) {
			e := newEnv(t)
			e.api.json("/hypixel/ranks/"+tc.Rank, tc.Players)
			inter := newInter(t, 1)
			if err := e.cog.List(ctx, inter, botInter("1"), tc.Rank, ""); err != nil {
				t.Fatal(err)
			}
			sent := inter.only()
			var players []ranktracker.Player
			if len(tc.Players) > 0 {
				if err := json.Unmarshal(tc.Players, &players); err != nil {
					t.Fatal(err)
				}
			}
			// The Go search control is also available on short lists, and the
			// final page of the whole list ends with ", and <last>".
			if tc.Reply.Pages == nil && len(players) > 1 {
				addOxfordAnd(tc.Reply.Embed, len(players))
				tc.Reply.Embed["footer"] = map[string]any{"text": "Page 1/1"}
				tc.Reply.Components = loadGolden(t).View.Start.Components
				buttons := tc.Reply.Components.([]any)[0].(map[string]any)["components"].([]any)
				buttons[2].(map[string]any)["disabled"] = true
			}
			useSearchEmoji(tc.Reply.Components)
			compareReply(t, tc.Rank, sent, tc.Reply)
			if sent.View != nil {
				sent.View.Stop()
			}
			if tc.Reply.Pages == nil {
				return
			}
			addOxfordAnd(tc.Reply.Pages[len(tc.Reply.Pages)-1], len(players))
			pages := ListPages(tc.Rank, players)
			if len(pages) != len(tc.Reply.Pages) {
				t.Fatalf("%d pages, want %d", len(pages), len(tc.Reply.Pages))
			}
			// The first page has the view's page footer; the sent embed is it.
			same(t, "page 1", sent.Embeds[0], tc.Reply.Pages[0])
			for i, page := range pages[1:] {
				same(t, fmt.Sprintf("page %d", i+2), toJSON(t, page), tc.Reply.Pages[i+1])
			}
		})
	}
}

func TestGoldenView(t *testing.T) {
	want := loadGolden(t).View
	pages := make([]*discordgo.MessageEmbed, 4)
	for i := range pages {
		pages[i] = &discordgo.MessageEmbed{Type: discordgo.EmbedTypeRich, Title: fmt.Sprintf("Page %d", i), Description: "x"}
	}
	view, err := NewRankListView(pages, botInter("1"))
	if err != nil {
		t.Fatal(err)
	}
	same(t, "first embed", toJSON(t, view.Embed()), want.Start.Embed)
	useSearchEmoji(want.Start.Components)
	same(t, "first components", toJSON(t, view.Components()), want.Start.Components)
	ctx := context.Background()
	for i, step := range want.Steps {
		if i == len(want.Steps)-1 {
			// The generator stops the view before its last step.
			view.Stop()
		}
		inter := newInter(t, 1)
		switch step.Action {
		case "previous":
			err = view.move(ctx, inter, -1, nil)
		case "next":
			err = view.move(ctx, inter, 1, nil)
		case "goto":
			err = view.gotoPage(ctx, inter, *step.Text, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		name := step.Action
		if step.Text != nil {
			name += " " + *step.Text
		}
		if view.Page() != step.Page {
			t.Errorf("%s: page %d, want %d", name, view.Page(), step.Page)
		}
		sent := inter.only()
		if step.Error != nil {
			if sent.Kind != "reply" || sent.Ephemeral != step.Ephemeral {
				t.Errorf("%s: sent %q (ephemeral %v)", name, sent.Kind, sent.Ephemeral)
			}
			// Text submissions now search instead of raising numeric errors.
			switch *step.Text {
			case "abc", "1_0":
				step.Error["title"], step.Error["description"] = "No matches", "No usernames match your search."
			case "":
				step.Error["title"], step.Error["description"] = "Invalid input", "Enter a page number or username."
			}
			same(t, name+" error", sent.Embeds[0], step.Error)
			continue
		}
		if sent.Kind != "update" {
			t.Errorf("%s: sent %q, want an update", name, sent.Kind)
		}
		same(t, name+" embed", sent.Embeds[0], step.Embed)
		useSearchEmoji(step.Components)
		same(t, name+" components", sent.Components, step.Components)
	}

	modal := view.GotoPageModal()
	if modal.Title != "Go to page or search" || len(modal.Inputs) != 1 {
		t.Fatal("missing search modal")
	}
	input := modal.Inputs[0]
	if input.Label != "Page number or username" || input.CustomID != GotoPageInput || input.MaxLength != 16 || !input.Required || input.Style != discordgo.TextInputShort {
		t.Fatalf("unexpected input: %+v", input)
	}
}
