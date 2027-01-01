package ranktracker

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

// golden.json is written by testdata/gen_golden.py from the Python tracker.
type golden struct {
	FormatRank map[string]string `json:"format_rank"`
	// RankChannels holds [channel id, ping] pairs.
	RankChannels map[string][][2]json.RawMessage `json:"rank_channels"`
	Events       []goldenEvent                   `json:"events"`
	Poll         goldenPoll                      `json:"poll"`
	Shrunken     []goldenShrunken                `json:"shrunken"`
}

type goldenEvent struct {
	Kind   string        `json:"kind"`
	Args   []string      `json:"args"`
	Alerts []goldenAlert `json:"alerts"`
}

type goldenAlert struct {
	ChannelID int64  `json:"channel_id"`
	ThreadID  *int64 `json:"thread_id"`
	// Payload is the outbox payload; its shape is Discord's message JSON.
	Payload map[string]any `json:"payload"`
}

type goldenPoll struct {
	Before store.Map[PlayerRank] `json:"before"`
	Lists  json.RawMessage       `json:"lists"`
	Alerts []goldenAlert         `json:"alerts"`
	State  store.Map[PlayerRank] `json:"state"`
}

type goldenShrunken struct {
	Before   store.Map[PlayerRank] `json:"before"`
	After    store.Map[PlayerRank] `json:"after"`
	Shrunken []string              `json:"shrunken"`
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

// goldenSubs rebuilds the generator's rank subscriptions in its order.
func goldenSubs(t *testing.T, g golden) *subscriptions.Subscriptions {
	t.Helper()
	var sections []subscriptions.RankSection
	for _, key := range []string{"youtube", "staff", "mojang", "special"} {
		sec := subscriptions.RankSection{Key: key}
		for _, pair := range g.RankChannels[key] {
			var subscribed subscriptions.Channel
			if err := json.Unmarshal(pair[0], &subscribed.ID); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(pair[1], &subscribed.Ping); err != nil {
				t.Fatal(err)
			}
			sec.Channels = append(sec.Channels, subscribed)
		}
		sections = append(sections, sec)
	}
	return &subscriptions.Subscriptions{Rank: sections}
}

// alertJSON turns an alert into the golden form. The credit footer is
// random in both bots, so it must be a credit footer and is then replaced.
func alertJSON(t *testing.T, alert store.Alert) goldenAlert {
	t.Helper()
	data, err := alert.Payload()
	if err != nil {
		t.Fatal(err)
	}
	return pendingJSON(t, alert.ChannelID, alert.ThreadID, data)
}

func pendingJSON(t *testing.T, channelID, threadID int64, payload []byte) goldenAlert {
	t.Helper()
	out := goldenAlert{ChannelID: channelID}
	if threadID != 0 {
		out.ThreadID = &threadID
	}
	if err := json.Unmarshal(payload, &out.Payload); err != nil {
		t.Fatal(err)
	}
	embeds, _ := out.Payload["embeds"].([]any)
	for _, raw := range embeds {
		embed, _ := raw.(map[string]any)
		footer, _ := embed["footer"].(map[string]any)
		if footer == nil {
			continue
		}
		text, _ := footer["text"].(string)
		if !slices.Contains(constants.CreditFooters[:], text) {
			t.Fatalf("footer %q is not a credit footer", text)
		}
		footer["text"] = "<credit>"
	}
	return out
}

func compareAlerts(t *testing.T, name string, got []store.Alert, want []goldenAlert) {
	t.Helper()
	converted := make([]goldenAlert, 0, len(got))
	for _, alert := range got {
		converted = append(converted, alertJSON(t, alert))
	}
	if !reflect.DeepEqual(converted, want) {
		gotJSON, _ := json.MarshalIndent(converted, "", " ")
		wantJSON, _ := json.MarshalIndent(want, "", " ")
		t.Fatalf("%s alerts differ\n got %s\nwant %s", name, gotJSON, wantJSON)
	}
}

func TestGoldenFormatRank(t *testing.T) {
	g := loadGolden(t)
	if len(g.FormatRank) == 0 {
		t.Fatal("no cases")
	}
	for rank, want := range g.FormatRank {
		if got := FormatRank(rank); got != want {
			t.Errorf("FormatRank(%q) = %q, Python %q", rank, got, want)
		}
	}
}

func TestGoldenEventAlerts(t *testing.T) {
	g := loadGolden(t)
	e := newEnv(t, envOptions{subs: goldenSubs(t, g)})
	for _, event := range g.Events {
		var alerts []store.Alert
		a := event.Args
		switch event.Kind {
		case "add":
			alerts = e.tracker.onRankAdd(a[0], a[1], a[2])
		case "remove":
			alerts = e.tracker.onRankRemove(a[0], a[1], a[2])
		case "name":
			alerts = e.tracker.onNameChange(a[0], a[1], a[2], a[3])
		case "change":
			alerts = e.tracker.onRankChange(a[0], a[1], a[2], a[3])
		default:
			t.Fatalf("kind %q", event.Kind)
		}
		compareAlerts(t, event.Kind+" "+a[1], alerts, event.Alerts)
	}
}

func TestGoldenPoll(t *testing.T) {
	g := loadGolden(t)
	e := newEnv(t, envOptions{subs: goldenSubs(t, g)})
	e.tracker.data.ResetLocal(g.Poll.Before.Clone())
	e.api.json(listsPath, string(g.Poll.Lists))
	if _, err := e.tracker.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	pending, err := e.db.DueAlerts(context.Background(), 1e300)
	if err != nil {
		t.Fatal(err)
	}
	var got []goldenAlert
	for _, alert := range pending {
		embeds := make([]any, 0, len(alert.Embeds))
		for _, raw := range alert.Embeds {
			embeds = append(embeds, raw)
		}
		payload, err := json.Marshal(map[string]any{"content": alert.Content, "embeds": embeds})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, pendingJSON(t, alert.ChannelID, alert.ThreadID, payload))
	}
	if !reflect.DeepEqual(got, g.Poll.Alerts) {
		gotJSON, _ := json.MarshalIndent(got, "", " ")
		wantJSON, _ := json.MarshalIndent(g.Poll.Alerts, "", " ")
		t.Fatalf("poll alerts differ\n got %s\nwant %s", gotJSON, wantJSON)
	}
	state := e.tracker.data.Data()
	if !slices.Equal(state.Keys(), g.Poll.State.Keys()) || !reflect.DeepEqual(plain(state), plain(&g.Poll.State)) {
		t.Fatalf("state %v, Python %v", plain(state), plain(&g.Poll.State))
	}
	// The saved row reads back as Python wrote it, key order included.
	raw, _, err := e.db.LoadState(context.Background(), StateName)
	if err != nil {
		t.Fatal(err)
	}
	var saved store.Map[PlayerRank]
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(saved.Keys(), g.Poll.State.Keys()) {
		t.Fatalf("saved order %v", saved.Keys())
	}
}

func TestGoldenShrunkenRanks(t *testing.T) {
	g := loadGolden(t)
	for i, tc := range g.Shrunken {
		got := ShrunkenRanks(&tc.Before, &tc.After)
		if len(got) == 0 && len(tc.Shrunken) == 0 {
			continue
		}
		if !slices.Equal(got, tc.Shrunken) {
			t.Errorf("case %d: %v, Python %v", i, got, tc.Shrunken)
		}
	}
}
