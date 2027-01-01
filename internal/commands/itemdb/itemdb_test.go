package itemdb

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// Ports of tests/test_items.py ItemTests that cover itemdb and item_views.

func TestSingleSoulRemovedDuringSearchKeepsTheSummary(t *testing.T) {
	db := &fakeDB{searchSouls: func(any) ([]mongostore.SoulRank, error) {
		return []mongostore.SoulRank{{Rank: "NON", Count: 1}}, nil
	}}
	cog := newTestCog(t, db, nil, nil)
	inter := &fakeInter{}
	if err := cog.SoulSearch(context.Background(), inter, SoulSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := len(inter.lastSend(t).Embeds); got != 1 {
		t.Fatalf("%d embeds, want 1", got)
	}
}

func TestLoreReplyIsDeferredAndFitsDiscordLimits(t *testing.T) {
	db := &fakeDB{getItem: func(uuid string) (types.Document, error) {
		if uuid != "item" {
			t.Errorf("uuid %q", uuid)
		}
		return doc("itemId", "ITEM", "lore", bson.A{strings.Repeat("x", 5000)}), nil
	}}
	cog := newTestCog(t, db, nil, nil)
	inter := &fakeInter{}
	if err := cog.ViewLore(context.Background(), inter, "view_lore|item"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inter.defers, []bot.DeferOptions{{Ephemeral: true, WithMessage: true}}) {
		t.Fatalf("defers %+v", inter.defers)
	}
	sent := inter.lastSend(t)
	if n := utf8.RuneCountInString(sent.Embeds[0].Description); n > 4096 {
		t.Fatalf("description has %d characters", n)
	}
	if !sent.Ephemeral {
		t.Fatal("the lore reply is not private")
	}
}

func TestOtherButtonsAreIgnored(t *testing.T) {
	cog := newTestCog(t, &fakeDB{}, nil, nil)
	inter := &fakeInter{}
	for _, id := range []string{"", "view_lore", "other|x", "VIEW_LORE|x"} {
		if err := cog.ViewLore(context.Background(), inter, id); err != nil {
			t.Fatal(err)
		}
	}
	if inter.deferCount() != 0 || len(inter.sends) != 0 {
		t.Fatal("an unrelated button got an answer")
	}
}

func TestMissingLoreItemGetsAnError(t *testing.T) {
	cog := newTestCog(t, &fakeDB{}, nil, nil)
	inter := &fakeInter{}
	if err := cog.ViewLore(context.Background(), inter, "view_lore|gone"); err != nil {
		t.Fatal(err)
	}
	sent := inter.lastSend(t)
	if sent.Embeds[0].Title != "Item Not Found" || sent.Embeds[0].Description != "This item is no longer in the database." || !sent.Ephemeral {
		t.Fatalf("reply %+v %+v", sent, sent.Embeds[0])
	}
}

func TestFailedLoreLookupIsMarkedForAnErrorReply(t *testing.T) {
	failure := errors.New("server selection timeout")
	db := &fakeDB{getItem: func(string) (types.Document, error) { return nil, failure }}
	cog := newTestCog(t, db, nil, nil)
	err := cog.ViewLore(context.Background(), &fakeInter{}, "view_lore|item")
	// OnButtonClick answers the user when it gets this error.
	var lookup *lookupError
	if !errors.As(err, &lookup) || !errors.Is(err, failure) {
		t.Fatalf("err %v", err)
	}
}

func TestMementosWithTheSameNameAreFoundTogether(t *testing.T) {
	cat := testCatalog(t, `{"items": [
		{"id": "TEST_MEMENTO", "name": "Test Memento", "category": "MEMENTO", "material": "PAPER"},
		{"id": "SLICE_RED", "name": "Cake Slice", "category": "MEMENTO", "material": "PAPER"},
		{"id": "SLICE_BLUE", "name": "Cake Slice", "category": "MEMENTO", "material": "PAPER"}
	]}`)
	cases := []struct {
		typed string
		want  any
	}{
		{"cake", bson.D{{Key: "$in", Value: bson.A{"SLICE_RED", "SLICE_BLUE"}}}},
		{"slice_red", "SLICE_RED"},
		{"test", "TEST_MEMENTO"},
	}
	for _, test := range cases {
		db := &fakeDB{}
		cog := newTestCog(t, db, nil, cat)
		choices := cog.MementoChoices(test.typed)
		if len(choices) != 1 {
			t.Fatalf("%s: %d choices, want 1", test.typed, len(choices))
		}
		number := int64(1)
		options := MementoSearchOptions{Memento: choices[0].Value.(string), Edition: &number}
		if err := cog.MementoSearch(context.Background(), &fakeInter{}, options); err != nil {
			t.Fatal(err)
		}
		want := []any{bson.D{{Key: "itemId", Value: test.want}, {Key: "extraAttributes.edition", Value: number}}}
		if !reflect.DeepEqual(db.searches, want) {
			t.Errorf("%s: searched %v, want %v", test.typed, db.searches, want)
		}
	}
}

func TestNonObjectQueryGetsAnErrorWithoutADatabaseCall(t *testing.T) {
	db := &fakeDB{}
	cog := newTestCog(t, db, nil, nil)
	inter := &fakeInter{}
	if err := cog.DoSearch(context.Background(), inter, bson.A{}, 1); err != nil {
		t.Fatal(err)
	}
	if db.searchCount() != 0 {
		t.Fatal("the database was searched")
	}
	if title := inter.errorTitle(t); title != "Invalid Query" {
		t.Fatalf("title %q", title)
	}
}

func TestRawSearchRejectsUsersOtherThanTheOwner(t *testing.T) {
	db := &fakeDB{}
	cog := newTestCog(t, db, nil, nil)
	var asked int64
	cog.isOwner = func(userID int64) bool {
		asked = userID
		return false
	}
	inter := &fakeInter{userID: 77}
	if err := cog.Search(context.Background(), inter, `{"$where": "sleep(1000)"}`); err != nil {
		t.Fatal(err)
	}
	if db.searchCount() != 0 {
		t.Fatal("the database was searched")
	}
	if asked != 77 {
		t.Fatalf("owner check got user %d", asked)
	}
	if title := inter.errorTitle(t); title != "Not Owner" {
		t.Fatalf("title %q", title)
	}
}

func TestDefaultOwnerCheckIsTheBotOwner(t *testing.T) {
	cog := New(Deps{})
	if reflect.ValueOf(cog.isOwner).Pointer() != reflect.ValueOf(bot.IsOwner).Pointer() {
		t.Fatal("the default owner check is not bot.IsOwner")
	}
}

func TestItemEmbedKeepsTheOwnerAndTimestamps(t *testing.T) {
	cog := newTestCog(t, &fakeDB{}, nil, nil)
	item := doc(
		"_id", "item",
		"coflUid", "cofl",
		"itemId", "TEST_MEMENTO",
		"friendlyName", "§cMemento",
		"rarity", "SPECIAL",
		"previousOwners", bson.A{},
		"currentOwner", sub("playerUuid", "player"),
		"start", int64(1700000000000),
		"lastChecked", int64(1700000000000),
		"extraAttributes", bson.D{},
	)
	embed, err := cog.renderer.MakeItemEmbed(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}
	if embed.Title != "Memento" {
		t.Fatalf("title %q", embed.Title)
	}
	if embed.Author.Name != "player" {
		t.Fatalf("author %q", embed.Author.Name)
	}
	if embed.Fields[0].Value != "item\n-# **Cofl UID:** cofl" {
		t.Fatalf("field 0 %q", embed.Fields[0].Value)
	}
	if !strings.Contains(embed.Fields[1].Value, "<t:1700000000:d>") {
		t.Fatalf("field 1 %q", embed.Fields[1].Value)
	}
}

func TestFailedOwnerLookupStillBuildsTheItemEmbed(t *testing.T) {
	cog := newTestCog(t, &fakeDB{}, fakePlayers{err: errors.New("player api down")}, nil)
	item := doc(
		"_id", "item",
		"coflUid", "cofl",
		"itemId", "TEST_MEMENTO",
		"previousOwners", bson.A{},
		"currentOwner", sub("playerUuid", "player"),
		"start", int64(1700000000000),
		"lastChecked", int64(1700000000000),
	)
	embed, err := cog.renderer.MakeItemEmbed(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}
	if embed.Author.Name != "player" {
		t.Fatalf("author %q", embed.Author.Name)
	}
	lines := cog.viewsLogs.Lines(slog.LevelError)
	if len(lines) != 1 || lines[0].Message != "Cannot load the owners of item item." {
		t.Fatalf("logs %+v", lines)
	}
}

func TestCancelledOwnerLookupStopsTheEmbed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cog := newTestCog(t, &fakeDB{}, fakePlayers{err: context.Canceled}, nil)
	item := doc("_id", "item", "itemId", "TEST_MEMENTO", "currentOwner", sub("playerUuid", "player"))
	if _, err := cog.renderer.MakeItemEmbed(ctx, item); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if lines := cog.viewsLogs.Lines(slog.LevelError); len(lines) != 0 {
		t.Fatalf("a cancelled lookup was logged: %+v", lines)
	}
}

func TestMissingItemFieldsShowAsUnknown(t *testing.T) {
	cog := newTestCog(t, &fakeDB{}, nil, nil)
	item := doc(
		"_id", "item",
		"itemId", "TEST_MEMENTO",
		"previousOwners", bson.A{sub("owner", sub("playerUuid", "old"))},
		"currentOwner", sub("playerUuid", "player"),
		"lastChecked", bson.D{},
	)
	embed, err := cog.renderer.MakeItemEmbed(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(embed.Fields[0].Value, "Cofl UID:** unknown") {
		t.Fatalf("field 0 %q", embed.Fields[0].Value)
	}
	if !strings.Contains(embed.Fields[1].Value, "since unknown") || !strings.Contains(embed.Fields[1].Value, "last seen unknown") {
		t.Fatalf("field 1 %q", embed.Fields[1].Value)
	}
	if embed.Fields[2].Value != "old (unknown - unknown)" {
		t.Fatalf("field 2 %q", embed.Fields[2].Value)
	}
}

// Ports of tests/test_items.py ViewTests for SoulSearchView.

func newSoulView(t *testing.T, count int, finder SoulFinder) *SoulSearchView {
	t.Helper()
	_, logger := logtest.New()
	view, err := NewSoulSearchView(nil, bson.D{}, count, &discordgo.MessageEmbed{Title: "Summary"}, finder, &Renderer{Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Stop)
	return view
}

func sortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestSoulButtonsDeferAndSerializeConcurrentPageLoads(t *testing.T) {
	db := &fakeDB{find: func(_ any, opts mongostore.FindOptions) ([]types.Document, error) {
		return []types.Document{doc("_id", strconv.FormatInt(opts.Skip, 10))}, nil
	}}
	view := newSoulView(t, 3, db)
	started, release := make(chan struct{}), make(chan struct{})
	view.makeEmbed = func(_ context.Context, item types.Document) (*discordgo.MessageEmbed, error) {
		id := item["_id"].(string)
		if id == "1" {
			close(started)
			<-release
		}
		return &discordgo.MessageEmbed{Title: id}, nil
	}
	secondDeferred := make(chan struct{})
	first := &fakeInter{}
	second := &fakeInter{onDefer: func() { close(secondDeferred) }}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Go(func() { errs <- view.changeItem(context.Background(), first, 1) })
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the first page never loaded")
	}
	wg.Go(func() { errs <- view.changeItem(context.Background(), second, 1) })
	select {
	case <-secondDeferred:
	case <-time.After(2 * time.Second):
		t.Fatal("the second press was not acknowledged while the first page loaded")
	}
	// The first press set the index before it signalled, and the second
	// cannot change it until the first releases the lock.
	if view.index != 1 {
		t.Fatalf("index %d", view.index)
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if view.embedCache[1].Title != "1" || view.embedCache[2].Title != "2" {
		t.Fatalf("cache %v %v", view.embedCache[1], view.embedCache[2])
	}
	if !view.Next.Disabled {
		t.Fatal("next is enabled on the last page")
	}
	if len(first.edits) != 1 || len(second.edits) != 1 {
		t.Fatalf("edits %d %d", len(first.edits), len(second.edits))
	}
	if second.edits[0].View != view.View || len(second.edits[0].Embeds) != 2 {
		t.Fatalf("edit %+v", second.edits[0])
	}
}

func TestFailedPageLoadStaysOnTheSameSoul(t *testing.T) {
	failure := errors.New("server selection timeout")
	db := &fakeDB{find: func(any, mongostore.FindOptions) ([]types.Document, error) { return nil, failure }}
	view := newSoulView(t, 3, db)
	inter := &fakeInter{}
	if err := view.changeItem(context.Background(), inter, 1); !errors.Is(err, failure) {
		t.Fatalf("err %v", err)
	}
	if view.Index() != 0 || len(inter.edits) != 0 {
		t.Fatalf("index %d after %d edits", view.Index(), len(inter.edits))
	}
}

func TestRemovedSoulDisablesTheEndOfTheResultList(t *testing.T) {
	view := newSoulView(t, 2, &fakeDB{})
	view.index = 1
	embed, err := view.CurrentEmbed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if embed != nil {
		t.Fatalf("embed %+v", embed)
	}
	// Both souls are gone, so the view steps back through each index.
	if view.Index() != 0 || view.Count() != 0 {
		t.Fatalf("index %d count %d", view.Index(), view.Count())
	}
	if !view.Next.Disabled || !view.Previous.Disabled {
		t.Fatal("a button is still enabled")
	}
}

func TestRemovedSoulShowsTheLastSoulThatExists(t *testing.T) {
	calls := 0
	db := &fakeDB{find: func(any, mongostore.FindOptions) ([]types.Document, error) {
		calls++
		if calls == 1 {
			return nil, nil
		}
		return []types.Document{doc("_id", "a")}, nil
	}}
	view := newSoulView(t, 2, db)
	view.makeEmbed = func(context.Context, types.Document) (*discordgo.MessageEmbed, error) {
		return &discordgo.MessageEmbed{}, nil
	}
	view.index = 1
	embed, err := view.CurrentEmbed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if embed == nil || embed.Footer.Text != "Item 1/1" {
		t.Fatalf("embed %+v", embed)
	}
	if view.Index() != 0 || view.Count() != 1 {
		t.Fatalf("index %d count %d", view.Index(), view.Count())
	}
}

func TestSoulPageCacheHasASizeLimit(t *testing.T) {
	db := &fakeDB{find: func(any, mongostore.FindOptions) ([]types.Document, error) {
		return []types.Document{doc("_id", "item")}, nil
	}}
	view := newSoulView(t, 5, db)
	view.cacheLimit = 2
	view.makeEmbed = func(context.Context, types.Document) (*discordgo.MessageEmbed, error) {
		return &discordgo.MessageEmbed{}, nil
	}
	for index := range 5 {
		view.index = index
		if _, err := view.CurrentEmbed(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := sortedKeys(view.itemCache); !slices.Equal(got, []int{3, 4}) {
		t.Fatalf("item cache %v", got)
	}
	want := bson.D{{Key: "extraAttributes.captured_date", Value: -1}, {Key: "_id", Value: 1}}
	if !reflect.DeepEqual(db.finds[0].Sort, want) || db.finds[0].Limit != 1 {
		t.Fatalf("find options %+v", db.finds[0])
	}
	if got := sortedKeys(view.embedCache); !slices.Equal(got, []int{3, 4}) {
		t.Fatalf("embed cache %v", got)
	}
}

func TestSoulButtonsStartAtTheFirstPage(t *testing.T) {
	view := newSoulView(t, 3, &fakeDB{})
	if !view.Previous.Disabled || view.Next.Disabled {
		t.Fatalf("previous %v next %v", view.Previous.Disabled, view.Next.Disabled)
	}
	components, _ := json.Marshal(view.Components())
	// Emoji-only buttons carry no label, as disnake sent them.
	want := `[{"components":[{"type":2,"style":1,"disabled":true,"emoji":{"name":"⬅️"},"custom_id":"` + view.Previous.CustomID +
		`"},{"type":2,"style":1,"disabled":false,"emoji":{"name":"➡️"},"custom_id":"` + view.Next.CustomID + `"}],"type":1}]`
	if string(components) != want {
		t.Fatalf("components %s\nwant %s", components, want)
	}
}

// Port of tests/test_contract.py test_discord_command_schema for /itemdb.

func TestCommandMatchesTheFixture(t *testing.T) {
	data, err := os.ReadFile("../../../tests/fixtures/commands.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture []json.RawMessage
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	var want any
	for _, raw := range fixture {
		var command struct{ Name string }
		if err := json.Unmarshal(raw, &command); err != nil {
			t.Fatal(err)
		}
		if command.Name == "itemdb" {
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
		}
	}
	if want == nil {
		t.Fatal("the fixture has no itemdb command")
	}
	payload, err := bot.Payload(Definition())
	if err != nil {
		t.Fatal(err)
	}
	var got any
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payload differs\n got %s", payload)
	}
}

func TestRegisterAddsTheCommandAndTheLoreHook(t *testing.T) {
	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatal(err)
	}
	_, logger := logtest.New()
	b, err := bot.New(context.Background(), bot.Options{
		Settings: config.Settings{BotToken: "test-token", StorageDir: t.TempDir()},
		Logger:   logger,
		Session:  session,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })
	if err := Register(b); err != nil {
		t.Fatal(err)
	}
	commands := b.Commands()
	if len(commands) != 1 || commands[0].Definition.Name != "itemdb" {
		t.Fatalf("commands %+v", commands)
	}
	command := commands[0]
	if len(command.Subcommands) != 8 || command.Autocomplete["memento-search memento"] == nil {
		t.Fatalf("handlers %+v", command)
	}
	for _, option := range command.Definition.Options {
		if command.Subcommands[option.Name] == nil {
			t.Fatalf("no handler for %s", option.Name)
		}
	}
}

func TestOptionsAreReadFromTheInteraction(t *testing.T) {
	options := optionMap{
		"edition":        {Name: "edition", Type: discordgo.ApplicationCommandOptionInteger, Value: float64(42)},
		"sender_rank":    {Name: "sender_rank", Type: discordgo.ApplicationCommandOptionString, Value: "[VIP]"},
		"recipient_name": {Name: "recipient_name", Type: discordgo.ApplicationCommandOptionString, Value: "Player"},
	}
	got := giftSearchOptions(options)
	edition := int64(42)
	want := GiftSearchOptions{Edition: &edition, SenderRank: types.RankVIP, RecipientName: "Player"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("options %+v", got)
	}
	if got := racingHelmSearchOptions(optionMap{}); got != (RacingHelmSearchOptions{}) {
		t.Fatalf("empty options %+v", got)
	}
}

func TestQueriesWithoutFiltersAskForArguments(t *testing.T) {
	db := &fakeDB{}
	cog := newTestCog(t, db, nil, nil)
	inter := &fakeInter{}
	if err := cog.ClaySearch(context.Background(), inter, GiftSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if title := inter.errorTitle(t); title != "Invalid Query" {
		t.Fatalf("title %q", title)
	}
	if db.searchCount() != 0 {
		t.Fatal("the database was searched")
	}
}

func TestOwnerSearchRejectsIntegersMongoDBCannotStore(t *testing.T) {
	db := &fakeDB{}
	cog := newTestCog(t, db, nil, nil)
	err := cog.Search(context.Background(), &fakeInter{}, `{"a": 9223372036854775808}`)
	if !errors.Is(err, errBigInt) {
		t.Fatalf("err %v", err)
	}
	if db.searchCount() != 0 {
		t.Fatal("the database was searched")
	}
}

func TestSearchResultsAreCachedAndShownWithButtons(t *testing.T) {
	result := doc("_id", "abc", "itemId", "TEST_MEMENTO", "currentOwner", sub("playerUuid", "p"), "lore", bson.A{"x"})
	db := &fakeDB{search: func(_ any, limit int) ([]types.Document, error) {
		if limit != 1 {
			t.Errorf("limit %d", limit)
		}
		return []types.Document{result}, nil
	}}
	cog := newTestCog(t, db, nil, nil)
	inter := &fakeInter{}
	if err := cog.BasketSearch(context.Background(), inter, BasketSearchOptions{BasketPlayerName: "x"}); err != nil {
		t.Fatal(err)
	}
	if len(db.cached) != 1 || db.cached[0]["_id"] != "abc" {
		t.Fatalf("cached %+v", db.cached)
	}
	sent := inter.lastSend(t)
	if sent.View == nil || len(sent.View.Items()) != 2 {
		t.Fatalf("view %+v", sent.View)
	}
}
