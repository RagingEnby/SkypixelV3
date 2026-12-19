package rankviews

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
)

// Port of tests/test_contract.py test_discord_command_schema for /ranks.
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
		if command.Name == "ranks" {
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
		}
	}
	if want == nil {
		t.Fatal("the fixture has no ranks command")
	}
	// The Go bot adds an optional query parameter to /ranks list.
	for _, option := range want.(map[string]any)["options"].([]any) {
		sub := option.(map[string]any)
		if sub["name"] == "list" {
			sub["options"] = append(sub["options"].([]any), map[string]any{
				"name":        "query",
				"description": "Page number or part of a username to filter by",
				"type":        float64(discordgo.ApplicationCommandOptionString),
			})
		}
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
		gotJSON, _ := json.MarshalIndent(got, "", " ")
		wantJSON, _ := json.MarshalIndent(want, "", " ")
		t.Fatalf("/ranks differs from the fixture\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestEverySubcommandHasAHandler(t *testing.T) {
	e := newEnv(t)
	command := e.cog.Command()
	var names []string
	for _, option := range command.Definition.Options {
		names = append(names, option.Name)
	}
	var handled []string
	for name := range command.Subcommands {
		handled = append(handled, name)
	}
	slices.Sort(names)
	slices.Sort(handled)
	if !slices.Equal(names, handled) {
		t.Fatalf("subcommands %v, handlers %v", names, handled)
	}
}

func playerB() *mojang.Player { return &mojang.Player{ID: "b", Name: "Player"} }

// Port of test_full_watchlist_rejects_new_players.
func TestFullWatchlistRejectsNewPlayers(t *testing.T) {
	e := newEnv(t)
	e.watch(t, `{"a": "rank"}`)
	e.players.add(playerB())
	e.cog.watchLimit = 1
	inter := newInter(t, 1)
	if err := e.cog.Watch(context.Background(), inter, "Player"); err != nil {
		t.Fatal(err)
	}
	if got := inter.title(); got != "Watchlist Full!" {
		t.Fatalf("title %q", got)
	}
	if got := e.saved(t); !reflect.DeepEqual(got, map[string]any{"a": "rank"}) {
		t.Fatalf("saved %v", got)
	}
}

// Port of WatchlistCommandTests.test_only_the_user_who_added_a_player_can_remove_them.
func TestOnlyTheUserWhoAddedAPlayerCanRemoveThem(t *testing.T) {
	e := newEnv(t)
	e.watch(t, `{"b": {"rankname": null, "name": "Player", "added_by": 1}}`)
	e.players.add(playerB())
	other := newInter(t, 2)
	if err := e.cog.Unwatch(context.Background(), other, "Player"); err != nil {
		t.Fatal(err)
	}
	if got := other.title(); got != "Not Your Player!" {
		t.Fatalf("title %q", got)
	}
	if !e.tracker.WatchList().Has("b") {
		t.Fatal("another user removed the player")
	}
	adder := newInter(t, 1)
	if err := e.cog.Unwatch(context.Background(), adder, "Player"); err != nil {
		t.Fatal(err)
	}
	if e.tracker.WatchList().Has("b") {
		t.Fatal("the player is still watched")
	}
	if got := adder.only(); got.Kind != "send" || got.Embeds[0]["title"] != "Removed From Watchlist" {
		t.Fatalf("sent %+v", got)
	}
}

// Two watch commands at once must not both take the last slot. Python ran
// on one event loop, so the check and the save could not interleave there.
func TestConcurrentWatchesCannotOverfillTheWatchlist(t *testing.T) {
	e := newEnv(t)
	e.cog.watchLimit = 1
	e.players.add(&mojang.Player{ID: "a", Name: "First"}, &mojang.Player{ID: "b", Name: "Second"})
	titles := watchAtOnce(t, e, "First", "Second")
	slices.Sort(titles)
	if want := []string{"Added To Watchlist", "Watchlist Full!"}; !slices.Equal(titles, want) {
		t.Fatalf("titles %v, want %v", titles, want)
	}
	if got := e.tracker.WatchList().Data().Len(); got != 1 {
		t.Fatalf("%d players watched, want 1", got)
	}
}

func TestConcurrentWatchesOfOnePlayerAddThemOnce(t *testing.T) {
	e := newEnv(t)
	e.players.add(playerB())
	titles := watchAtOnce(t, e, "Player", "player")
	slices.Sort(titles)
	if want := []string{"Added To Watchlist", "Already Watching!"}; !slices.Equal(titles, want) {
		t.Fatalf("titles %v, want %v", titles, want)
	}
}

// watchAtOnce runs one watch command per name after every lookup has
// started, and returns the titles they answered with.
func watchAtOnce(t *testing.T, e *env, names ...string) []string {
	t.Helper()
	gate := make(chan struct{})
	e.players.mu.Lock()
	e.players.gate = gate
	e.players.mu.Unlock()
	inters := make([]*fakeInter, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		inters[i] = newInter(t, int64(i+1))
		wg.Go(func() { errs[i] = e.cog.Watch(context.Background(), inters[i], name) })
	}
	close(gate)
	wg.Wait()
	titles := make([]string, 0, len(names))
	for i, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		titles = append(titles, inters[i].title())
	}
	return titles
}

func TestWatchPassesOnLookupErrors(t *testing.T) {
	e := newEnv(t)
	e.players.err = errors.New("player API down")
	inter := newInter(t, 1)
	for _, run := range []func() error{
		func() error { return e.cog.Watch(context.Background(), inter, "Player") },
		func() error { return e.cog.Unwatch(context.Background(), inter, "Player") },
	} {
		if err := run(); !errors.Is(err, e.players.err) {
			t.Fatalf("error %v", err)
		}
	}
	if sent := inter.messages(); len(sent) != 0 {
		t.Fatalf("sent %+v; the bot's error handler answers instead", sent)
	}
}

func TestUpdateExpiresTheCachedRankLists(t *testing.T) {
	e := newEnv(t)
	e.api.json("/hypixel/ranks", []byte(`{"youtube": [{"id": "a", "name": "A"}]}`))
	e.api.json("/hypixel/rank/Player", []byte(`{"rankname": "§c[YOUTUBE] Player"}`))
	ctx := context.Background()
	if _, err := e.ranks.RankLists(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ranks.RankLists(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.api.count("/hypixel/ranks"); got != 1 {
		t.Fatalf("%d list fetches before the update, want 1", got)
	}
	if err := e.cog.Update(ctx, newInter(t, 1), "Player"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ranks.RankLists(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.api.count("/hypixel/ranks"); got != 2 {
		t.Fatalf("%d list fetches after the update, want 2", got)
	}
}

func TestCountsPassOnAPIErrors(t *testing.T) {
	e := newEnv(t)
	inter := newInter(t, 1)
	err := e.cog.Counts(context.Background(), inter)
	if err == nil {
		t.Fatal("no error for a missing counts endpoint")
	}
	if sent := inter.messages(); len(sent) != 0 {
		t.Fatalf("sent %+v", sent)
	}
}

// Port of test_rank_buttons_cannot_move_outside_the_page_list.
func TestRankButtonsCannotMoveOutsideThePageList(t *testing.T) {
	view, err := NewRankListView([]*discordgo.MessageEmbed{{Type: discordgo.EmbedTypeRich, Title: "Only page"}}, botInter("1"))
	if err != nil {
		t.Fatal(err)
	}
	defer view.Stop()
	inter := newInter(t, 1)
	for _, delta := range []int{-1, 1} {
		if err := view.move(context.Background(), inter, delta, nil); err != nil {
			t.Fatal(err)
		}
		if view.Page() != 0 {
			t.Fatalf("page %d after a move of %d", view.Page(), delta)
		}
	}
	if !view.before.Disabled || !view.after.Disabled {
		t.Fatal("the arrows of a one page list are enabled")
	}
}

func TestRankListViewNeedsAPage(t *testing.T) {
	if _, err := NewRankListView(nil, botInter("1")); !errors.Is(err, ErrNoPages) {
		t.Fatalf("error %v", err)
	}
}

// The go to page modal and the timeout both change the view, so a submit
// that loses the race to the timeout must not turn the buttons back on.
func TestGotoPageAfterTheTimeoutKeepsTheButtonsOff(t *testing.T) {
	pages := []*discordgo.MessageEmbed{{Title: "1"}, {Title: "2"}, {Title: "3"}}
	view, err := NewRankListView(pages, botInter("1"))
	if err != nil {
		t.Fatal(err)
	}
	view.Stop()
	for _, button := range []*bot.Button{view.before, view.jump, view.after} {
		button.Disabled = true
	}
	inter := newInter(t, 1)
	if err := view.gotoPage(context.Background(), inter, "2", nil); err != nil {
		t.Fatal(err)
	}
	if got := inter.only(); got.Kind != "reply" || !got.Ephemeral || got.Embeds[0]["title"] != "Expired" {
		t.Fatalf("sent %+v", got)
	}
	if view.Page() != 0 || !view.after.Disabled {
		t.Fatal("an expired view moved")
	}
}

func TestListPagesOfAnEmptyRank(t *testing.T) {
	pages := ListPages("youtube", nil)
	if len(pages) != 1 || pages[0].Description != "" || pages[0].Title != "[YOUTUBE] Ranks! (0)" {
		t.Fatalf("pages %+v", pages)
	}
	if pages[0].Color != ranktracker.RankColor("youtube") {
		t.Fatalf("color %d", pages[0].Color)
	}
}

func TestUnwatchPreservesReplacementDuringOwnerCheck(t *testing.T) {
	e := newEnv(t)
	e.players.add(&mojang.Player{ID: "b", Name: "Player"})
	e.watch(t, `{"b":{"name":"Player","added_by":1}}`)
	e.cog.isOwner = func(int64) bool {
		e.watch(t, `{"b":{"name":"Player","added_by":3}}`)
		return true
	}
	inter := newInter(t, 2)
	if err := e.cog.Unwatch(t.Context(), inter, "Player"); err != nil {
		t.Fatal(err)
	}
	entry, ok := e.tracker.WatchList().Get("b")
	if !ok || !entry.AddedByUser(3) || inter.title() != "Watchlist Changed!" {
		t.Fatalf("entry %+v, response %q", entry, inter.title())
	}
}

func TestSearchRankList(t *testing.T) {
	ctx := context.Background()
	players := []ranktracker.Player{{Name: "VioletSky"}, {Name: "WinterSky"}, {Name: "ZebraSky"}}
	for i := 0; i < 240; i++ {
		players = append(players, ranktracker.Player{Name: fmt.Sprintf("Player%03d", i)})
	}
	pages := ListPages("youtube", players)
	v, err := NewRankListView(pages, botInter("1"))
	if err != nil {
		t.Fatal(err)
	}
	defer v.Stop()
	v.rank, v.players = "youtube", players
	submit := func(q string) message {
		t.Helper()
		i := newInter(t, 1)
		if err := v.gotoPage(ctx, i, q, nil); err != nil {
			t.Fatal(err)
		}
		return i.only()
	}
	submit("3")
	submit("player")
	submit("2")
	if v.Page() != 1 || v.Embed().Footer.Text != `Page 2/4 • Searching for "player"` {
		t.Fatal(v.Embed().Footer)
	}
	submit(" sKy ")
	e := v.Embed()
	if e.Title != "[YOUTUBE] Ranks! (3)" || e.Description != "Violet**Sky**, Winter**Sky**, and Zebra**Sky**" || e.Footer.Text != `Page 1/1 • Searching for "sKy"` {
		t.Fatalf("%+v", e)
	}
	buttons := v.Components()[0].(discordgo.ActionsRow).Components
	if len(buttons) != 4 || v.jump.Emoji.Name != "🔍" || v.clear.Label != "Clear search" || !v.before.Disabled || !v.after.Disabled {
		t.Fatal("wrong filtered controls")
	}
	for _, q := range []string{"missing", "2"} {
		if !submit(q).Ephemeral || v.Embed() != e {
			t.Fatal("invalid input changed results")
		}
	}
	if err := v.clearSearch(ctx, newInter(t, 1), nil); err != nil {
		t.Fatal(err)
	}
	if v.Embed() != pages[2] || v.Embed().Footer.Text != "Page 3/3" || len(v.Components()[0].(discordgo.ActionsRow).Components) != 3 {
		t.Fatal("original page not restored")
	}
}

func TestSearchHighlightEscapesMarkdown(t *testing.T) {
	ctx := context.Background()
	players := []ranktracker.Player{
		{Name: "4Rrz_"},
		{Name: "4Rrz__"},
		{Name: "_4Rrz_"},
		{Name: "a_b_c"},
		{Name: "SkySky"},
	}
	v, err := NewRankListView(ListPages("youtube", players), botInter("1"))
	if err != nil {
		t.Fatal(err)
	}
	defer v.Stop()
	v.rank, v.players = "youtube", players

	cases := []struct {
		query string
		want  string
	}{
		{"_", `4Rrz**\_**, 4Rrz**\_\_**, **\_**4Rrz**\_**, and a**\_**b**\_**c`},
		{"b", `a\_**b**\_c`},
		{"sky", `**SkySky**`},
	}
	for _, tc := range cases {
		inter := newInter(t, 1)
		if err := v.gotoPage(ctx, inter, tc.query, nil); err != nil {
			t.Fatal(err)
		}
		if got := v.Embed().Description; got != tc.want {
			t.Errorf("query %q: got %q, want %q", tc.query, got, tc.want)
		}
	}
}

func TestListWithQuery(t *testing.T) {
	ctx := context.Background()
	players := []ranktracker.Player{{Name: "VioletSky"}, {Name: "4Rrz_"}, {Name: "Player1_0"}}
	for i := 0; i < 240; i++ {
		players = append(players, ranktracker.Player{Name: fmt.Sprintf("Player%03d", i)})
	}
	body, err := json.Marshal(players)
	if err != nil {
		t.Fatal(err)
	}

	e := newEnv(t)
	e.api.json("/hypixel/ranks/youtube", body)

	// Numeric query opens directly on that page.
	inter := newInter(t, 1)
	if err := e.cog.List(ctx, inter, botInter("1"), "youtube", "2"); err != nil {
		t.Fatal(err)
	}
	sent := inter.only()
	if sent.View != nil {
		defer sent.View.Stop()
	}
	footer := sent.Embeds[0]["footer"].(map[string]any)["text"]
	if sent.Kind != "send" || sent.View == nil || footer != "Page 2/3" {
		t.Fatalf("numeric query sent %+v", sent)
	}
	buttons := sent.Components.([]any)[0].(map[string]any)["components"].([]any)
	if len(buttons) != 3 || buttons[0].(map[string]any)["disabled"] == true || buttons[2].(map[string]any)["disabled"] == true {
		t.Fatalf("unexpected page 2 buttons: %+v", buttons)
	}

	// Out-of-range page returns an ephemeral error without creating a view.
	for _, bad := range []string{"0", "99"} {
		errInter := newInter(t, 1)
		if err := e.cog.List(ctx, errInter, botInter("1"), "youtube", bad); err != nil {
			t.Fatal(err)
		}
		got := errInter.only()
		if got.Kind != "error" || !got.Ephemeral || got.View != nil || got.Embeds[0]["title"] != "Invalid Page" {
			t.Fatalf("bad page %q sent %+v", bad, got)
		}
	}

	// Text query filters, bolds matches, and shows the Clear search button.
	searchInter := newInter(t, 1)
	if err := e.cog.List(ctx, searchInter, botInter("1"), "youtube", " _ "); err != nil {
		t.Fatal(err)
	}
	searchSent := searchInter.only()
	if searchSent.View != nil {
		defer searchSent.View.Stop()
	}
	if searchSent.Embeds[0]["title"] != "[YOUTUBE] Ranks! (2)" ||
		searchSent.Embeds[0]["description"] != `4Rrz**\_** and Player1**\_**0` ||
		searchSent.Embeds[0]["footer"].(map[string]any)["text"] != `Page 1/1 • Searching for "_"` {
		t.Fatalf("text query embed %+v", searchSent.Embeds[0])
	}
	if searchButtons := searchSent.View.Components()[0].(discordgo.ActionsRow).Components; len(searchButtons) != 4 {
		t.Fatalf("expected 4 buttons including Clear search, got %d", len(searchButtons))
	}

	// Underscore-containing numbers search usernames rather than jumping pages.
	underInter := newInter(t, 1)
	if err := e.cog.List(ctx, underInter, botInter("1"), "youtube", "1_0"); err != nil {
		t.Fatal(err)
	}
	underSent := underInter.only()
	if underSent.View != nil {
		defer underSent.View.Stop()
	}
	if underSent.Embeds[0]["description"] != `Player**1\_0**` {
		t.Fatalf("1_0 embed %+v", underSent.Embeds[0])
	}

	// Missing match returns an ephemeral error.
	missInter := newInter(t, 1)
	if err := e.cog.List(ctx, missInter, botInter("1"), "youtube", "nobody"); err != nil {
		t.Fatal(err)
	}
	missSent := missInter.only()
	if missSent.Kind != "error" || !missSent.Ephemeral || missSent.View != nil || missSent.Embeds[0]["title"] != "No matches" {
		t.Fatalf("missing query sent %+v", missSent)
	}

	// Single-player rank still supports query highlighting without a view.
	e.api.json("/hypixel/ranks/mojang", []byte(`[{"id":"1","name":"4Rrz_"}]`))
	singleInter := newInter(t, 1)
	if err := e.cog.List(ctx, singleInter, botInter("1"), "mojang", "_"); err != nil {
		t.Fatal(err)
	}
	singleSent := singleInter.only()
	if singleSent.View != nil || singleSent.Embeds[0]["description"] != `4Rrz**\_**` ||
		singleSent.Embeds[0]["footer"].(map[string]any)["text"] != `Page 1/1 • Searching for "_"` {
		t.Fatalf("single-player query sent %+v", singleSent)
	}
}

func TestListPagesOxfordComma(t *testing.T) {
	if got := ListPages("youtube", []ranktracker.Player{{Name: "Alice"}})[0].Description; got != "Alice" {
		t.Fatalf("1 player: %q", got)
	}
	if got := ListPages("youtube", []ranktracker.Player{{Name: "Bob"}, {Name: "Alice"}})[0].Description; got != "Alice and Bob" {
		t.Fatalf("2 players: %q", got)
	}
	if got := ListPages("youtube", []ranktracker.Player{{Name: "Charlie"}, {Name: "Alice"}, {Name: "Bob"}})[0].Description; got != "Alice, Bob, and Charlie" {
		t.Fatalf("3 players: %q", got)
	}
	players := make([]ranktracker.Player, 240)
	for i := range players {
		players[i] = ranktracker.Player{Name: fmt.Sprintf("Player%03d", i)}
	}
	pages := ListPages("youtube", players)
	if len(pages) < 2 {
		t.Fatalf("expected multiple pages, got %d", len(pages))
	}
	for i, page := range pages[:len(pages)-1] {
		if strings.Contains(page.Description, "and ") {
			t.Errorf("non-final page %d contains 'and ': %q", i+1, page.Description)
		}
	}
	last := pages[len(pages)-1].Description
	if !strings.HasSuffix(last, ", and Player239") {
		t.Fatalf("last page %q missing oxford comma suffix", last)
	}
}
