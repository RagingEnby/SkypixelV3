package owner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

func TestParseRequest(t *testing.T) {
	tests := []struct {
		content string
		want    Request
	}{
		{"runtime", Request{Action: "runtime", Args: []string{}}},
		{"tracker-state auctions", Request{Action: "tracker-state", Args: []string{"auctions"}}},
		{"  tracker-state   auctions  ", Request{Action: "tracker-state", Args: []string{"auctions"}}},
		{"```\ntracker-state auctions\n```", Request{Action: "tracker-state", Args: []string{"auctions"}}},
		{"```py\nreload-catalog\n```", Request{Action: "reload-catalog", Args: []string{}}},
		{"```runtime```", Request{Action: "runtime", Args: []string{}}},
		{"`servers`", Request{Action: "servers", Args: []string{}}},
		{"\u2068help\u2069", Request{Action: "help", Args: []string{}}},
		{"\u2068```\u2069\nhelp\n```", Request{Action: "help", Args: []string{}}},
		{"tracker-state \u201cmotd\u201d", Request{Action: "tracker-state", Args: []string{`"motd"`}}},
		// A plain message is read whole, so a second line is an argument.
		{"runtime\nextra", Request{Action: "runtime", Args: []string{"extra"}}},
		{"", Request{}},
		{"   \n ", Request{}},
		{"```\n```", Request{}},
		{"``````", Request{}},
	}
	for _, test := range tests {
		if got := ParseRequest(test.content); !reflect.DeepEqual(got, test.want) {
			t.Errorf("ParseRequest(%q) = %#v, want %#v", test.content, got, test.want)
		}
	}
}

// fakeState is a state table.
type fakeState struct {
	rows  map[string]string
	err   error
	asked []string
}

func (f *fakeState) LoadState(_ context.Context, tracker string) (json.RawMessage, bool, error) {
	f.asked = append(f.asked, tracker)
	if f.err != nil {
		return nil, false, f.err
	}
	row, ok := f.rows[tracker]
	if !ok {
		return nil, false, nil
	}
	return json.RawMessage(row), true, nil
}

// fakeCatalog records loads.
type fakeCatalog struct {
	items []types.SkyblockItem
	err   error
	dirs  []string
}

func (f *fakeCatalog) Load(_ context.Context, storageDir string) error {
	f.dirs = append(f.dirs, storageDir)
	return f.err
}

func (f *fakeCatalog) Items() []types.SkyblockItem { return f.items }

var testStarted time.Time = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func newActions(state *fakeState, catalog *fakeCatalog) *Actions {
	deps := ActionDeps{
		StateNames: []string{"zones", "auctions", "motd"},
		StorageDir: "/storage",
		Servers:    func() []int64 { return []int64{1, 2} },
		Started:    testStarted,
		Now: func() time.Time {
			return testStarted.Add(26*time.Hour + 3*time.Minute + 4*time.Second + 600*time.Millisecond)
		},
		Stats: func() RuntimeStats {
			return RuntimeStats{GoVersion: "go1.26.0", Goroutines: 42, HeapInUse: 3 << 20, Sys: 25 << 19, NumGC: 7}
		},
	}
	if state != nil {
		deps.State = state
	}
	if catalog != nil {
		deps.Catalog = catalog
	}
	return NewActions(deps)
}

func TestUnknownActionGoesThroughTheFailurePath(t *testing.T) {
	command, reactor, logs := newCommand(newActions(nil, nil), true)
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```py\nimport os\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	want := "Error while running code:\n```py\nowner.UnknownActionError: unknown action \"import\"; send help for the list\n```"
	if len(inter.sent) != 1 || inter.sent[0].Content != want {
		t.Errorf("sent %+v", inter.sent)
	}
	if !slices.Equal(reactor.reactions, []string{"1/2 " + FailureEmoji}) {
		t.Errorf("reactions %q", reactor.reactions)
	}
	if got := logs.Messages(slog.LevelError); !slices.Equal(got, []string{"The owner command failed."}) {
		t.Errorf("errors %q", got)
	}
	if inter.deferred != 1 {
		t.Errorf("deferred %d times", inter.deferred)
	}
}

func TestAMessageWithNoActionFails(t *testing.T) {
	command, reactor, _ := newCommand(newActions(nil, nil), true)
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	want := "Error while running code:\n```py\nowner.NoActionError: " + NoActionError{}.Error() + "\n```"
	if len(inter.sent) != 1 || inter.sent[0].Content != want {
		t.Errorf("sent %+v", inter.sent)
	}
	if !slices.Equal(reactor.reactions, []string{"1/2 " + FailureEmoji}) {
		t.Errorf("reactions %q", reactor.reactions)
	}
}

func TestAnActionSendsItsOutputThenTheSuccessReply(t *testing.T) {
	command, reactor, _ := newCommand(newActions(nil, nil), true)
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("servers")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	want := []bot.Message{{Ephemeral: true, Content: "The bot is in 2 servers."}, {Ephemeral: true, Content: "Code ran without errors."}}
	if !reflect.DeepEqual(inter.sent, want) {
		t.Errorf("sent %+v", inter.sent)
	}
	if !slices.Equal(reactor.reactions, []string{"1/2 " + SuccessEmoji}) {
		t.Errorf("reactions %q", reactor.reactions)
	}
}

func TestANilTargetMessageNamesNoAction(t *testing.T) {
	err := newActions(nil, nil).Run(context.Background(), Call{Interaction: &fakeInteraction{}})
	if !errors.As(err, new(NoActionError)) {
		t.Errorf("error %v", err)
	}
}

func TestActionArguments(t *testing.T) {
	actions := newActions(&fakeState{}, &fakeCatalog{})
	tests := []struct {
		req   Request
		usage string
	}{
		{Request{Action: "runtime", Args: []string{"x"}}, "runtime"},
		{Request{Action: "help", Args: []string{"x"}}, "help"},
		{Request{Action: "servers", Args: []string{"x"}}, "servers"},
		{Request{Action: "reload-catalog", Args: []string{"x"}}, "reload-catalog"},
		{Request{Action: "tracker-state"}, "tracker-state <name>"},
		{Request{Action: "tracker-state", Args: []string{"a", "b"}}, "tracker-state <name>"},
	}
	for _, test := range tests {
		_, err := actions.Do(context.Background(), test.req)
		var usage UsageError
		if !errors.As(err, &usage) || usage.Usage != test.usage {
			t.Errorf("Do(%v) error %v", test.req, err)
		}
	}
}

func TestHelpListsTheActions(t *testing.T) {
	actions := newActions(nil, nil)
	got, err := actions.Do(context.Background(), Request{Action: "help"})
	if err != nil {
		t.Fatal(err)
	}
	want := "Owner actions:\n" +
		"`help`: list the actions.\n" +
		"`tracker-state <name>`: show a tracker's saved state.\n" +
		"`reload-catalog`: load the item catalog again.\n" +
		"`runtime`: show the Go version, uptime, goroutines, and memory.\n" +
		"`servers`: show how many servers the bot is in.\n" +
		"State names: auctions, motd, zones"
	if got != want {
		t.Errorf("help\n got %q\nwant %q", got, want)
	}
	if names := actions.Names(); !slices.Equal(names, []string{"help", "tracker-state", "reload-catalog", "runtime", "servers"}) {
		t.Errorf("names %v", names)
	}
}

func TestTrackerStateShowsTheSavedRow(t *testing.T) {
	state := &fakeState{rows: map[string]string{"motd": `{"motd": "Hypixel"}`}}
	actions := newActions(state, nil)
	got, err := actions.Do(context.Background(), Request{Action: "tracker-state", Args: []string{"motd"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "```json\n{\"motd\": \"Hypixel\"}\n```"; got != want {
		t.Errorf("got %q", got)
	}

	// A name no tracker uses is refused before the database is read.
	_, err = actions.Do(context.Background(), Request{Action: "tracker-state", Args: []string{"outbox"}})
	var unknown UnknownStateError
	if !errors.As(err, &unknown) || err.Error() != `no tracker saves state as "outbox"; the names are auctions, motd, zones` {
		t.Errorf("unknown name error %v", err)
	}
	if !slices.Equal(state.asked, []string{"motd"}) {
		t.Errorf("read rows %v", state.asked)
	}

	_, err = actions.Do(context.Background(), Request{Action: "tracker-state", Args: []string{"zones"}})
	if !errors.As(err, new(MissingStateError)) || err.Error() != "the zones state is not saved yet" {
		t.Errorf("missing row error %v", err)
	}

	state.err = errors.New("database is locked")
	_, err = actions.Do(context.Background(), Request{Action: "tracker-state", Args: []string{"motd"}})
	if !errors.Is(err, state.err) {
		t.Errorf("load error %v", err)
	}

	_, err = newActions(nil, nil).Do(context.Background(), Request{Action: "tracker-state", Args: []string{"motd"}})
	if !errors.As(err, new(MissingDependencyError)) {
		t.Errorf("no database error %v", err)
	}
}

func TestTrackerStateIsCutToOneMessage(t *testing.T) {
	document := `["` + strings.Repeat("é", 2500) + "```" + strings.Repeat("x", 2500) + `"]`
	state := &fakeState{rows: map[string]string{"auctions": document}}
	got, err := newActions(state, nil).Do(context.Background(), Request{Action: "tracker-state", Args: []string{"auctions"}})
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(got); n > MessageLimit || n < MessageLimit-10 {
		t.Errorf("%d characters", n)
	}
	if !strings.HasPrefix(got, "```json\n[\"éé") || strings.Count(got, "```") != 2 {
		t.Errorf("got %q", got[:40])
	}
	total := utf8.RuneCountInString(strings.ReplaceAll(document, "```", "``\u200b`"))
	block, note, ok := strings.Cut(got, "\n```\n")
	kept := utf8.RuneCountInString(strings.TrimPrefix(block, "```json\n"))
	if !ok || note != "Cut to the first "+itoa(kept)+" of "+itoa(total)+" characters." {
		t.Errorf("note %q", note)
	}

	// A fence inside a short document cannot end the block.
	state.rows["auctions"] = "[\"```\"]"
	got, err = newActions(state, nil).Do(context.Background(), Request{Action: "tracker-state", Args: []string{"auctions"}})
	if err != nil || got != "```json\n[\"``\u200b`\"]\n```" {
		t.Errorf("got %q, %v", got, err)
	}
}

func itoa(n int) string {
	data, _ := json.Marshal(n)
	return string(data)
}

func TestReloadCatalog(t *testing.T) {
	catalog := &fakeCatalog{items: make([]types.SkyblockItem, 3)}
	actions := newActions(nil, catalog)
	got, err := actions.Do(context.Background(), Request{Action: "reload-catalog"})
	if err != nil || got != "Loaded 3 items." {
		t.Errorf("got %q, %v", got, err)
	}
	if !slices.Equal(catalog.dirs, []string{"/storage"}) {
		t.Errorf("loaded from %v", catalog.dirs)
	}
	catalog.err = errors.New("no source works")
	if _, err := actions.Do(context.Background(), Request{Action: "reload-catalog"}); !errors.Is(err, catalog.err) {
		t.Errorf("load error %v", err)
	}
	_, err = newActions(nil, nil).Do(context.Background(), Request{Action: "reload-catalog"})
	if !errors.As(err, new(MissingDependencyError)) || err.Error() != "the bot has no item catalog" {
		t.Errorf("no catalog error %v", err)
	}
}

func TestRuntimeStats(t *testing.T) {
	got, err := newActions(nil, nil).Do(context.Background(), Request{Action: "runtime"})
	if err != nil {
		t.Fatal(err)
	}
	want := "Go version: go1.26.0\n" +
		"Uptime: 26h3m5s\n" +
		"Goroutines: 42\n" +
		"Heap in use: 3.0 MiB\n" +
		"Memory from the OS: 12.5 MiB\n" +
		"GC cycles: 7"
	if got != want {
		t.Errorf("runtime\n got %q\nwant %q", got, want)
	}
	// Without a start time there is no uptime line, and the real stats
	// are read.
	actions := NewActions(ActionDeps{})
	got, err = actions.Do(context.Background(), Request{Action: "runtime"})
	if err != nil || strings.Contains(got, "Uptime") || !strings.Contains(got, "Goroutines: ") {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestServers(t *testing.T) {
	got, err := newActions(nil, nil).Do(context.Background(), Request{Action: "servers"})
	if err != nil || got != "The bot is in 2 servers." {
		t.Errorf("got %q, %v", got, err)
	}
	_, err = NewActions(ActionDeps{}).Do(context.Background(), Request{Action: "servers"})
	if !errors.As(err, new(MissingDependencyError)) {
		t.Errorf("no server list error %v", err)
	}
}

func TestReadRuntimeStats(t *testing.T) {
	stats := ReadRuntimeStats()
	if stats.GoVersion == "" || stats.Goroutines < 1 || stats.Sys == 0 {
		t.Errorf("stats %+v", stats)
	}
}

func TestRegisterKeepsTheRunner(t *testing.T) {
	actions := NewActions(ActionDeps{})
	if command := New(Deps{Runner: actions}); command.Runner() != actions {
		t.Error("the command lost its runner")
	}
}

func TestExecuteKeepsStateAndErrorsPrivate(t *testing.T) {
	actions := newActions(&fakeState{rows: map[string]string{"motd": `{"value":"private"}`}}, nil)
	for _, text := range []string{"tracker-state motd", "tracker-state unknown"} {
		command, _, _ := newCommand(actions, true)
		inter := &fakeInteraction{userID: constants.OwnerID, target: target(text)}
		if err := command.Execute(t.Context(), inter); err != nil {
			t.Fatal(err)
		}
		if !inter.privateDefer || len(inter.sent) == 0 {
			t.Fatalf("%s missing private defer or reply", text)
		}
		for _, msg := range inter.sent {
			if !msg.Ephemeral {
				t.Errorf("%s produced a public reply", text)
			}
		}
	}
}
