package owner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery/deliverytest"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
)

// fakeInteraction is a message command interaction.
type fakeInteraction struct {
	userID       int64
	target       *discordgo.Message
	deferred     int
	privateDefer bool
	mu           sync.Mutex
	sent         []bot.Message
	// marker is set by test runners, like the Python test's inter.marker.
	marker int64
}

func (f *fakeInteraction) UserID() int64                     { return f.userID }
func (f *fakeInteraction) TargetMessage() *discordgo.Message { return f.target }

func (f *fakeInteraction) Send(_ context.Context, msg bot.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, msg)
	return nil
}

func (f *fakeInteraction) Defer(_ context.Context, opts bot.DeferOptions) error {
	f.privateDefer = opts.Ephemeral
	f.deferred++
	return nil
}

// fakeReactor records reactions.
type fakeReactor struct {
	mu        sync.Mutex
	reactions []string
	err       error
}

func (f *fakeReactor) React(_ context.Context, channelID, messageID, emoji string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reactions = append(f.reactions, channelID+"/"+messageID+" "+emoji)
	return f.err
}

func newCommand(runner Runner, owner bool) (*Command, *fakeReactor, *logtest.Recorder) {
	reactor := &fakeReactor{}
	logs, logger := logtest.New()
	command := New(Deps{
		Runner:  runner,
		Reactor: reactor,
		IsOwner: func(int64) bool { return owner },
		Logger:  logger,
	})
	return command, reactor, logs
}

func target(content string) *discordgo.Message {
	return &discordgo.Message{ID: "2", ChannelID: "1", Content: content}
}

// Port of test_owner_command_checks_the_owner_before_it_runs_code.
func TestOwnerCommandChecksTheOwnerBeforeItRunsCode(t *testing.T) {
	ran := false
	command, reactor, _ := newCommand(RunnerFunc(func(context.Context, Call) error {
		ran = true
		return errors.New("should not run")
	}), false)
	inter := &fakeInteraction{userID: 5, target: target("```py\nraise RuntimeError('should not run')\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Error("the code ran")
	}
	if len(inter.sent) != 1 || inter.sent[0].Embeds[0].Title != "Not Owner" {
		t.Fatalf("sent %+v", inter.sent)
	}
	if !inter.sent[0].Ephemeral {
		t.Error("owner checks must reply privately")
	}
	if inter.deferred != 0 || len(reactor.reactions) != 0 {
		t.Errorf("deferred %d, reactions %q", inter.deferred, reactor.reactions)
	}
}

// Port of test_owner_command_retains_its_execution_context. Python ran
// "inter.marker = bot.owner_id"; here the runner gets the interaction and
// the source, and sets the marker itself.
func TestOwnerCommandRetainsItsExecutionContext(t *testing.T) {
	var got Call
	command, reactor, _ := newCommand(RunnerFunc(func(_ context.Context, call Call) error {
		got = call
		call.Interaction.(*fakeInteraction).marker = 42
		return nil
	}), true)
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```py\ninter.marker = bot.owner_id\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	if inter.marker != 42 {
		t.Error("the runner did not get the interaction")
	}
	if got.Source != "inter.marker = bot.owner_id\n" || got.Message != inter.target {
		t.Errorf("call %+v", got)
	}
	if inter.deferred != 1 {
		t.Errorf("deferred %d times", inter.deferred)
	}
	// A successful run answers the deferred response.
	if want := []bot.Message{{Ephemeral: true, Content: "Code ran without errors."}}; !reflect.DeepEqual(inter.sent, want) {
		t.Errorf("sent %+v", inter.sent)
	}
	if want := []string{"1/2 " + SuccessEmoji}; !slices.Equal(reactor.reactions, want) {
		t.Errorf("reactions %q", reactor.reactions)
	}
}

// Port of test_owner_command_success_survives_a_failed_reaction.
func TestOwnerCommandSuccessSurvivesAFailedReaction(t *testing.T) {
	command, reactor, logs := newCommand(RunnerFunc(func(context.Context, Call) error { return nil }), true)
	reactor.err = deliverytest.Forbidden()
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```py\npass\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	if got := logs.Messages(slog.LevelWarn); !slices.Equal(got, []string{"Cannot react to the owner command message."}) {
		t.Errorf("warnings %q", got)
	}
	if want := []bot.Message{{Ephemeral: true, Content: "Code ran without errors."}}; !reflect.DeepEqual(inter.sent, want) {
		t.Errorf("sent %+v", inter.sent)
	}
}

func TestFailedRunReactsAndShowsTheError(t *testing.T) {
	command, reactor, logs := newCommand(RunnerFunc(func(context.Context, Call) error {
		return errors.New(strings.Repeat("e", 3000) + "end")
	}), true)
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```py\nx\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	if len(inter.sent) != 1 {
		t.Fatalf("sent %+v", inter.sent)
	}
	content := inter.sent[0].Content
	const prefix, suffix = "Error while running code:\n```py\n", "```"
	if !strings.HasPrefix(content, prefix) || !strings.HasSuffix(content, "end\n"+suffix) {
		t.Errorf("content %q", content)
	}
	if body := strings.TrimSuffix(strings.TrimPrefix(content, prefix), suffix); len([]rune(body)) != errorLimit {
		t.Errorf("error text has %d code points, want %d", len([]rune(body)), errorLimit)
	}
	if want := []string{"1/2 " + FailureEmoji}; !slices.Equal(reactor.reactions, want) {
		t.Errorf("reactions %q", reactor.reactions)
	}
	if got := logs.Messages(slog.LevelError); !slices.Equal(got, []string{"The owner command failed."}) {
		t.Errorf("errors %q", got)
	}
}

func TestPanickingRunIsReported(t *testing.T) {
	command, _, _ := newCommand(RunnerFunc(func(context.Context, Call) error { panic("boom") }), true)
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```py\nx\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	if len(inter.sent) != 1 || !strings.Contains(inter.sent[0].Content, "panic: boom") {
		t.Errorf("sent %+v", inter.sent)
	}
}

func TestBothReturnsPanicsAsErrors(t *testing.T) {
	err := both(func() error { panic("first") }, func() error { return nil })
	var panicked *safego.PanicError
	if !errors.As(err, &panicked) || panicked.Value != "first" {
		t.Fatalf("got %v, want the first call's panic", err)
	}
	err = both(func() error { panic("first") }, func() error { panic("second") })
	if text := err.Error(); !strings.Contains(text, "panic: first") || !strings.Contains(text, "panic: second") {
		t.Errorf("got %q, want both panics", text)
	}
}

// panickingReactor panics on every reaction. The reaction runs on its own
// goroutine, so before the fix the panic stopped the process.
type panickingReactor struct{}

func (panickingReactor) React(context.Context, string, string, string) error {
	panic("react failed")
}

func TestPanickingReactionIsReturned(t *testing.T) {
	command, _, _ := newCommand(RunnerFunc(func(context.Context, Call) error { return nil }), true)
	command.reactor = panickingReactor{}
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```py\nx\n```")}
	err := command.Execute(context.Background(), inter)
	var panicked *safego.PanicError
	if !errors.As(err, &panicked) || panicked.Value != "react failed" {
		t.Fatalf("got %v, want the reaction panic", err)
	}
	if len(inter.sent) != 1 || inter.sent[0].Content != "Code ran without errors." {
		t.Errorf("sent %+v", inter.sent)
	}
}

func TestDefaultRunnerRunsNothing(t *testing.T) {
	command, reactor, _ := newCommand(nil, true)
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("```py\nimport os\n```")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	want := "Error while running code:\n```py\nowner.NoRunnerError: " + NoRunnerError{}.Error() + "\n```"
	if len(inter.sent) != 1 || inter.sent[0].Content != want {
		t.Errorf("sent %+v", inter.sent)
	}
	if !slices.Equal(reactor.reactions, []string{"1/2 " + FailureEmoji}) {
		t.Errorf("reactions %q", reactor.reactions)
	}
}

func TestReactionNetworkErrorIsReturned(t *testing.T) {
	command, reactor, _ := newCommand(RunnerFunc(func(context.Context, Call) error { return nil }), true)
	reactor.err = errors.New("connection reset")
	inter := &fakeInteraction{userID: constants.OwnerID, target: target("x\ny")}
	if err := command.Execute(context.Background(), inter); err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("error %v", err)
	}
	// The reply still went out, as asyncio.gather ran both.
	if len(inter.sent) != 1 {
		t.Errorf("sent %+v", inter.sent)
	}
}

func TestOwnerCheckUsesTheOwnerID(t *testing.T) {
	command := New(Deps{})
	if !command.isOwner(constants.OwnerID) || command.isOwner(1) {
		t.Error("the default owner check is wrong")
	}
}

type goldenFile struct {
	Payload  map[string]any `json:"payload"`   // disnake's command body
	GuildIDs []int64        `json:"guild_ids"` // the servers it is registered in
	NotOwner map[string]any `json:"not_owner"` // disnake's Embed.to_dict()
	Sources  []struct {
		Content string `json:"content"`
		Code    string `json:"code"`
	} `json:"sources"`
}

func loadGolden(t *testing.T) goldenFile {
	t.Helper()
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var out goldenFile
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// pyIndent is textwrap.indent(text, prefix): it prefixes every line that is
// not only whitespace.
func pyIndent(text, prefix string) string {
	lines := strings.SplitAfter(text, "\n")
	var out strings.Builder
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			out.WriteString(prefix)
		}
		out.WriteString(line)
	}
	return out.String()
}

func TestGoldenSourceMatchesPython(t *testing.T) {
	cases := loadGolden(t).Sources
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, tc := range cases {
		// Python wrapped the source in an async function before compiling.
		got := "async def temp_func():\n" + pyIndent(Source(tc.Content), "    ") + "\n"
		if got != tc.Code {
			t.Errorf("Source(%q)\n got %q\nwant %q", tc.Content, got, tc.Code)
		}
	}
}

func TestGoldenNotOwnerEmbed(t *testing.T) {
	want := loadGolden(t).NotOwner
	command, _, _ := newCommand(nil, false)
	inter := &fakeInteraction{userID: 5, target: target("x")}
	if err := command.Execute(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(inter.sent[0].Embeds[0])
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	for _, embed := range []map[string]any{got, want} {
		footer := embed["footer"].(map[string]any)
		if !slices.Contains(constants.CreditFooters[:], footer["text"].(string)) {
			t.Errorf("footer %q", footer["text"])
		}
		delete(footer, "text")
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("embed\n got %v\nwant %v", got, want)
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no network in tests")
}

// The command's sync payload and server match disnake's.
func TestRegisterMatchesThePythonCommand(t *testing.T) {
	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: failingTransport{}}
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
	if _, err := Register(b, nil); err != nil {
		t.Fatal(err)
	}
	commands := b.Commands()
	if len(commands) != 1 {
		t.Fatalf("%d commands", len(commands))
	}
	golden := loadGolden(t)
	if !slices.Equal(commands[0].GuildIDs, golden.GuildIDs) {
		t.Errorf("guilds %v, want %v", commands[0].GuildIDs, golden.GuildIDs)
	}
	payload, err := bot.Payload(commands[0].Definition)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(golden.Payload)
	var wantMap map[string]any
	_ = json.Unmarshal(want, &wantMap)
	if !reflect.DeepEqual(got, wantMap) {
		t.Errorf("payload\n got %s\nwant %s", payload, want)
	}
	// A second registration is refused, as disnake refused a duplicate.
	if _, err := Register(b, nil); err == nil {
		t.Error("registered Execute twice")
	}
}
