package logger

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/delivery/deliverytest"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

var secrets = []string{"token-secret", "mongodb://user:pw@host"}

type sent struct {
	ChannelID int64
	Options   delivery.SendOptions
}

type fakeSender struct {
	muted bool
	mu    sync.Mutex
	sent  []sent
	err   error
}

func (f *fakeSender) SendToChannel(_ context.Context, channelID int64, opts delivery.SendOptions) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sent{channelID, opts})
	return &discordgo.Message{}, f.err
}

func (f *fakeSender) Muted() bool { return f.muted }

func (f *fakeSender) all() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

type fakeGuilds map[string]*discordgo.Guild

func (g fakeGuilds) Guild(id string) (*discordgo.Guild, error) {
	if guild, ok := g[id]; ok {
		return guild, nil
	}
	return nil, discordgo.ErrStateNotFound
}

// fakeDMs records DM sends. block, when set, holds each send until closed.
type fakeDMs struct {
	mu    sync.Mutex
	sent  []string
	err   error
	block chan struct{}
}

func (f *fakeDMs) SendDM(_ context.Context, channelID string, content string) error {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, channelID+": "+content)
	return f.err
}

func (f *fakeDMs) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// fakeResponder is a command interaction's response side.
type fakeResponder struct {
	done      bool
	loading   bool
	messages  []*discordgo.InteractionResponseData
	followups []*discordgo.WebhookParams
	deleted   bool
}

func (f *fakeResponder) ResponseDone() bool { return f.done }

func (f *fakeResponder) SendMessage(_ context.Context, data *discordgo.InteractionResponseData) error {
	f.messages = append(f.messages, data)
	f.done = true
	return nil
}

func (f *fakeResponder) OriginalResponse(context.Context) (*discordgo.Message, error) {
	var flags discordgo.MessageFlags
	if f.loading {
		flags = discordgo.MessageFlagsLoading
	}
	return &discordgo.Message{Flags: flags}, nil
}

func (f *fakeResponder) DeleteOriginal(context.Context) error {
	f.deleted = true
	return nil
}

func (f *fakeResponder) Followup(_ context.Context, params *discordgo.WebhookParams) (*discordgo.Message, error) {
	f.followups = append(f.followups, params)
	return &discordgo.Message{}, nil
}

type testCog struct {
	*Cog
	sender *fakeSender
	dms    *fakeDMs
	logs   *logtest.Recorder
	db     *store.DB
}

func openDB(t *testing.T) *store.DB {
	t.Helper()
	_, logger := logtest.New()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "skypixel.db"), "", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newCog(t *testing.T, guilds fakeGuilds) *testCog {
	t.Helper()
	db := openDB(t)
	sender := &fakeSender{}
	dms := &fakeDMs{}
	logs, logger := logtest.New()
	cog, err := New(context.Background(), Deps{Delivery: sender, Guilds: guilds, DMs: dms, DB: db, Secrets: secrets, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return &testCog{Cog: cog, sender: sender, dms: dms, logs: logs, db: db}
}

// goldenGuilds are the servers the generator cached.
func goldenGuilds() fakeGuilds {
	return fakeGuilds{
		"1066589212348006401": {ID: "1066589212348006401", Name: "Dev *Server*", Icon: "a_icon"},
		"1150164916578299000": {ID: "1150164916578299000", Name: "Plain"},
	}
}

type golden struct {
	CommandLog []struct {
		Name     string                 `json:"name"`
		Payload  *discordgo.Interaction `json:"payload"`
		Expected map[string]any         `json:"expected"` // disnake's Embed.to_dict()
	} `json:"command_log"`
	CheckErrors []struct {
		Name     string         `json:"name"`
		Reason   string         `json:"reason"`
		Expected map[string]any `json:"expected"` // disnake's Embed.to_dict()
	} `json:"check_errors"`
	CommandErrors []struct {
		Name     string                 `json:"name"`
		Message  string                 `json:"message"`
		Trace    string                 `json:"trace"`
		Payload  *discordgo.Interaction `json:"payload"`
		Expected struct {
			Channel int64            `json:"channel"`
			Content string           `json:"content"`
			Embeds  []map[string]any `json:"embeds"` // disnake's Embed.to_dict()
			Reply   map[string]any   `json:"reply"`
		} `json:"expected"`
	} `json:"command_errors"`
	DMLog []struct {
		Name    string `json:"name"`
		Message struct {
			ID          string `json:"id"`
			Content     string `json:"content"`
			Attachments []struct {
				Filename string `json:"filename"`
				URL      string `json:"url"`
			} `json:"attachments"`
			Author *discordgo.User `json:"author"`
			Guild  bool            `json:"guild"`
		} `json:"message"`
		Expected *struct {
			Channel int64          `json:"channel"`
			Embed   map[string]any `json:"embed"` // disnake's Embed.to_dict()
		} `json:"expected"`
	} `json:"dm_log"`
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

// asMap turns a value into generic JSON. Python sends "inline": false,
// which discordgo leaves out, so those keys are dropped. The random credit
// footer text is checked and then dropped when dropFooter is set.
func asMap(t *testing.T, value any, dropFooter bool) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if fields, ok := out["fields"].([]any); ok {
		for _, field := range fields {
			if m, ok := field.(map[string]any); ok && m["inline"] == false {
				delete(m, "inline")
			}
		}
	}
	if dropFooter {
		footer, _ := out["footer"].(map[string]any)
		text, _ := footer["text"].(string)
		if !slices.Contains(constants.CreditFooters[:], text) {
			t.Errorf("footer %q is not a credit footer", text)
		}
		delete(footer, "text")
	}
	return out
}

func sameEmbed(t *testing.T, got, want any, dropFooter bool) {
	t.Helper()
	gotMap, wantMap := asMap(t, got, dropFooter), asMap(t, want, dropFooter)
	if !reflect.DeepEqual(gotMap, wantMap) {
		gotJSON, _ := json.Marshal(gotMap)
		wantJSON, _ := json.Marshal(wantMap)
		t.Errorf("embed\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestGoldenCommandLogEmbeds(t *testing.T) {
	cases := loadGolden(t).CommandLog
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	cog := newCog(t, goldenGuilds())
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			sameEmbed(t, cog.CommandLogEmbed(tc.Payload), tc.Expected, false)
		})
	}
}

func TestGoldenCheckErrorEmbeds(t *testing.T) {
	reasons := map[string]bot.CheckReason{
		"UserNotAPatron":       bot.UserNotAPatron,
		"UserNotInDevServer":   bot.UserNotInDevServer,
		"DevServerUnavailable": bot.DevServerUnavailable,
		"CheckFailed":          bot.CheckFailed,
	}
	cases := loadGolden(t).CheckErrors
	if len(cases) != len(reasons) {
		t.Fatalf("%d cases, want %d", len(cases), len(reasons))
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			reason, ok := reasons[tc.Reason]
			if !ok {
				t.Fatalf("unknown reason %q", tc.Reason)
			}
			sameEmbed(t, CheckErrorEmbed(&bot.CheckFailure{Reason: reason, Message: "x"}), tc.Expected, true)
		})
	}
}

func TestGoldenCommandErrors(t *testing.T) {
	cases := loadGolden(t).CommandErrors
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			cog := newCog(t, goldenGuilds())
			cog.trace = func(error) string { return tc.Trace }
			resp := &fakeResponder{}
			err := cog.CommandError(context.Background(), tc.Payload, resp, &bot.InvokeError{Err: errors.New(tc.Message)})
			if err != nil {
				t.Fatal(err)
			}
			sends := cog.sender.all()
			if len(sends) != 1 {
				t.Fatalf("sent %d messages, want 1", len(sends))
			}
			got := sends[0]
			if got.ChannelID != tc.Expected.Channel || got.Options.Content != tc.Expected.Content {
				t.Errorf("sent to %d with %q", got.ChannelID, got.Options.Content)
			}
			if len(got.Options.Embeds) != len(tc.Expected.Embeds) {
				t.Fatalf("%d embeds, want %d", len(got.Options.Embeds), len(tc.Expected.Embeds))
			}
			sameEmbed(t, got.Options.Embeds[0], tc.Expected.Embeds[0], false)
			sameEmbed(t, got.Options.Embeds[1], tc.Expected.Embeds[1], true)
			if len(resp.messages) != 1 || resp.messages[0].Flags != discordgo.MessageFlagsEphemeral {
				t.Fatalf("replies %+v", resp.messages)
			}
			sameEmbed(t, resp.messages[0].Embeds[0], tc.Expected.Reply, true)
			for _, secret := range secrets {
				data, _ := json.Marshal(got.Options.Embeds)
				if strings.Contains(string(data), secret) {
					t.Errorf("the error log shows the secret %q", secret)
				}
			}
			if got := cog.logs.Messages(slog.LevelError); len(got) != 1 || !strings.HasPrefix(got[0], "Command ") {
				t.Errorf("error logs %q", got)
			}
		})
	}
}

func TestGoldenDMLog(t *testing.T) {
	cases := loadGolden(t).DMLog
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			cog := newCog(t, goldenGuilds())
			message := &discordgo.Message{ID: tc.Message.ID, ChannelID: "5", Content: tc.Message.Content, Author: tc.Message.Author}
			if tc.Message.Guild {
				message.GuildID = "1"
			}
			for _, attachment := range tc.Message.Attachments {
				message.Attachments = append(message.Attachments, &discordgo.MessageAttachment{Filename: attachment.Filename, URL: attachment.URL})
			}
			if err := cog.Message(context.Background(), message); err != nil {
				t.Fatal(err)
			}
			sends := cog.sender.all()
			if tc.Expected == nil {
				if len(sends) != 0 || len(cog.dms.all()) != 0 {
					t.Fatalf("sent %+v and DMs %q, want nothing", sends, cog.dms.all())
				}
				return
			}
			if len(sends) != 1 || sends[0].ChannelID != tc.Expected.Channel {
				t.Fatalf("sent %+v", sends)
			}
			sameEmbed(t, sends[0].Options.Embed, tc.Expected.Embed, false)
		})
	}
}

func dmMessage(content string, attachments ...*discordgo.MessageAttachment) *discordgo.Message {
	return &discordgo.Message{
		ID:          "1300000000000000100",
		ChannelID:   "77",
		Content:     content,
		Attachments: attachments,
		Author:      &discordgo.User{ID: "1", Username: "user", GlobalName: "User"},
	}
}

// Port of test_attachments_are_linked_and_the_notice_is_sent_once.
func TestAttachmentsAreLinkedAndTheNoticeIsSentOnce(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	message := dmMessage("",
		&discordgo.MessageAttachment{URL: "link", Filename: "a.png"},
		&discordgo.MessageAttachment{URL: strings.Repeat("x", 600), Filename: "b.png"},
	)
	ctx := context.Background()
	if err := cog.Message(ctx, message); err != nil {
		t.Fatal(err)
	}
	sends := cog.sender.all()
	if len(sends) != 1 {
		t.Fatalf("sent %d messages", len(sends))
	}
	embed := sends[0].Options.Embed
	var fields [][2]string
	for _, field := range embed.Fields {
		fields = append(fields, [2]string{field.Name, field.Value})
	}
	if want := [][2]string{{"a.png", "link"}, {"b.png", strings.Repeat("x", 600)}}; !reflect.DeepEqual(fields, want) {
		t.Errorf("fields %q", fields)
	}
	if embed.Color != constants.DefaultEmbedColor {
		t.Errorf("color %d", embed.Color)
	}
	if got := cog.dms.all(); !reflect.DeepEqual(got, []string{"77: " + DMNotice}) {
		t.Errorf("DMs %q", got)
	}
	if value, ok := cog.notices.Get("1"); !ok || !value {
		t.Error("the notice was not saved")
	}
	if err := cog.Message(ctx, message); err != nil {
		t.Fatal(err)
	}
	if got := len(cog.dms.all()); got != 1 {
		t.Errorf("sent the notice %d times", got)
	}
	// The saved notice survives a restart.
	again, err := New(ctx, Deps{Delivery: cog.sender, Guilds: fakeGuilds{}, DMs: cog.dms, DB: cog.db})
	if err != nil {
		t.Fatal(err)
	}
	if !again.notices.Has("1") {
		t.Error("the notice state did not load")
	}
}

// Port of test_long_dm_text_is_cut_before_attachment_links.
func TestLongDMTextIsCutBeforeAttachmentLinks(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	var attachments []*discordgo.MessageAttachment
	for i := range 10 {
		attachments = append(attachments, &discordgo.MessageAttachment{URL: strings.Repeat("u", 230), Filename: string(rune('0'+i)) + ".png"})
	}
	if err := cog.Message(context.Background(), dmMessage(strings.Repeat("t", 4000), attachments...)); err != nil {
		t.Fatal(err)
	}
	sends := cog.sender.all()
	if len(sends) != 1 {
		t.Fatalf("sent %d messages", len(sends))
	}
	embed := sends[0].Options.Embed
	if got := embedLen(embed); got > 6000 {
		t.Errorf("length %d", got)
	}
	for _, field := range embed.Fields {
		if field.Value != strings.Repeat("u", 230) {
			t.Errorf("field %q was cut", field.Name)
		}
	}
	if len(embed.Fields) != 10 {
		t.Errorf("%d fields", len(embed.Fields))
	}
	if len(embed.Description) >= 4000 {
		t.Errorf("description length %d", len(embed.Description))
	}
}

func embedLen(embed *discordgo.MessageEmbed) int {
	total := len(embed.Title) + len(embed.Description)
	for _, field := range embed.Fields {
		total += len(field.Name) + len(field.Value)
	}
	if embed.Author != nil {
		total += len(embed.Author.Name)
	}
	return total
}

// Port of test_check_errors_use_a_private_followup.
func TestCheckErrorsUseAPrivateFollowup(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	resp := &fakeResponder{done: true}
	inter := &discordgo.Interaction{ID: "1", Type: discordgo.InteractionApplicationCommand, Data: discordgo.ApplicationCommandInteractionData{Name: "ranks"}}
	failure := &bot.CheckFailure{Reason: bot.UserNotAPatron, Message: "Missing role"}
	if err := cog.CommandError(context.Background(), inter, resp, failure); err != nil {
		t.Fatal(err)
	}
	if len(resp.followups) != 1 {
		t.Fatalf("%d followups", len(resp.followups))
	}
	followup := resp.followups[0]
	if followup.Embeds[0].Title != "Patron Only" {
		t.Errorf("title %q", followup.Embeds[0].Title)
	}
	if followup.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Error("the followup is public")
	}
	if resp.deleted {
		t.Error("deleted a response that was not loading")
	}
	if len(cog.sender.all()) != 0 {
		t.Error("a check failure went to the error log")
	}
}

func TestCheckErrorsDeleteTheThinkingMessage(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	resp := &fakeResponder{done: true, loading: true}
	inter := &discordgo.Interaction{ID: "1", Type: discordgo.InteractionApplicationCommand, Data: discordgo.ApplicationCommandInteractionData{Name: "ranks"}}
	if err := cog.CommandError(context.Background(), inter, resp, &bot.CheckFailure{Reason: bot.UserNotInDevServer}); err != nil {
		t.Fatal(err)
	}
	if !resp.deleted || len(resp.followups) != 1 || resp.followups[0].Embeds[0].Title != "Not In Dev Server" {
		t.Errorf("deleted %v, followups %+v", resp.deleted, resp.followups)
	}
}

func TestCommandErrorSendFailureSkipsTheReply(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	cog.sender.err = errors.New("connection reset")
	resp := &fakeResponder{}
	inter := &discordgo.Interaction{ID: "1", Type: discordgo.InteractionApplicationCommand, Data: discordgo.ApplicationCommandInteractionData{Name: "ranks"}}
	if err := cog.CommandError(context.Background(), inter, resp, &bot.InvokeError{Err: errors.New("boom")}); err == nil {
		t.Fatal("no error")
	}
	if len(resp.messages) != 0 {
		t.Errorf("replied %+v", resp.messages)
	}
}

func TestFormatTrace(t *testing.T) {
	if got := formatTrace(errors.New("boom")); got != "*errors.errorString: boom\n" {
		t.Errorf("trace %q", got)
	}
	panicked := &bot.PanicError{Value: "bad", Stack: []byte("goroutine 1")}
	if got := formatTrace(panicked); got != "goroutine 1\npanic: bad\n" {
		t.Errorf("trace %q", got)
	}
}

func TestSlashCommandLogsAndSends(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	inter := &discordgo.Interaction{
		ID:   "1300000000000000000",
		Type: discordgo.InteractionApplicationCommand,
		User: &discordgo.User{ID: "7", Username: "bob", Discriminator: "0"},
		Data: discordgo.ApplicationCommandInteractionData{Name: "ranks", Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: "rank", Type: discordgo.ApplicationCommandOptionString, Value: "MVP+"},
		}},
	}
	if err := cog.SlashCommand(context.Background(), inter); err != nil {
		t.Fatal(err)
	}
	if got := cog.logs.Messages(slog.LevelInfo); !reflect.DeepEqual(got, []string{"bob used /ranks rank:MVP+"}) {
		t.Errorf("logs %q", got)
	}
	sends := cog.sender.all()
	if len(sends) != 1 || sends[0].ChannelID != constants.CommandLogChannel || sends[0].Options.Embed.Title != "/ranks rank:MVP+" {
		t.Errorf("sent %+v", sends)
	}
}

func TestNoticeFailureIsLoggedAndRetriedLater(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	cog.dms.err = deliverytest.Forbidden()
	ctx := context.Background()
	if err := cog.Message(ctx, dmMessage("hi")); err != nil {
		t.Fatal(err)
	}
	if got := cog.logs.Messages(slog.LevelWarn); !reflect.DeepEqual(got, []string{"Cannot send the DM notice to user."}) {
		t.Errorf("warnings %q", got)
	}
	if cog.notices.Has("1") {
		t.Error("saved a notice that was not sent")
	}
	cog.dms.err = nil
	if err := cog.Message(ctx, dmMessage("hi")); err != nil {
		t.Fatal(err)
	}
	if !cog.notices.Has("1") || len(cog.dms.all()) != 2 {
		t.Errorf("saved %v after %d sends", cog.notices.Has("1"), len(cog.dms.all()))
	}
}

func TestNoticeWaitsWhileTheBotIsMuted(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	cog.sender.muted = true
	for _, want := range []int{0, 1} {
		if err := cog.Message(context.Background(), dmMessage("hi")); err != nil {
			t.Fatal(err)
		}
		if got := len(cog.dms.all()); got != want {
			t.Errorf("muted %v: %d notices, want %d", cog.sender.muted, got, want)
		}
		cog.sender.muted = false
	}
}

func TestNoticeNetworkErrorIsReturned(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	cog.dms.err = errors.New("connection reset")
	if err := cog.Message(context.Background(), dmMessage("hi")); err == nil {
		t.Fatal("no error")
	}
	if len(cog.sending) != 0 {
		t.Error("the user stayed in the sending set")
	}
}

func TestTwoQuickDMsSendOneNotice(t *testing.T) {
	cog := newCog(t, fakeGuilds{})
	cog.dms.block = make(chan struct{})
	ctx := context.Background()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := cog.Message(ctx, dmMessage("one")); err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		cog.mu.Lock()
		sending := cog.sending["1"]
		cog.mu.Unlock()
		if sending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first notice never started")
		}
		time.Sleep(time.Millisecond)
	}
	if err := cog.Message(ctx, dmMessage("two")); err != nil {
		t.Fatal(err)
	}
	close(cog.dms.block)
	wg.Wait()
	if got := len(cog.dms.all()); got != 1 {
		t.Errorf("sent %d notices", got)
	}
	if got := len(cog.sender.all()); got != 2 {
		t.Errorf("logged %d DMs", got)
	}
}

func TestPrettifyCommandFormatsNumbers(t *testing.T) {
	for _, tc := range []struct {
		value float64
		want  string
	}{
		{5, "5"},
		{-3, "-3"},
		{1.5, "1.5"},
		{0.1, "0.1"},
		{1e20, "1e+20"},
	} {
		inter := &discordgo.Interaction{Type: discordgo.InteractionApplicationCommand, Data: discordgo.ApplicationCommandInteractionData{
			Name:    "x",
			Options: []*discordgo.ApplicationCommandInteractionDataOption{{Name: "n", Type: discordgo.ApplicationCommandOptionNumber, Value: tc.value}},
		}}
		if got := PrettifyCommand(inter); got != "/x n:"+tc.want {
			t.Errorf("%v: %q", tc.value, got)
		}
	}
}

func TestLastRunes(t *testing.T) {
	for _, tc := range []struct {
		text string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 3, "def"},
		{"ééé漢😀", 2, "漢😀"},
		{"abc", 0, ""},
	} {
		if got := lastRunes(tc.text, tc.n); got != tc.want {
			t.Errorf("lastRunes(%q, %d) = %q, want %q", tc.text, tc.n, got, tc.want)
		}
	}
}

// failingTransport fails every request, so the test bot never reaches
// Discord.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no network in tests")
}

func TestRegisterLoadsTheNoticeState(t *testing.T) {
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
	cog, err := Register(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if cog.notices.Tracker() != NoticeTracker || !slices.Equal(cog.secrets, []string{"test-token", ""}) {
		t.Errorf("tracker %q, secrets %q", cog.notices.Tracker(), cog.secrets)
	}
}

func TestInteractionTokenNeverReachesErrorReport(t *testing.T) {
	c := newCog(t, nil)
	i := &discordgo.Interaction{ID: "100", Token: "example-interaction", User: &discordgo.User{ID: "1"}, Type: discordgo.InteractionApplicationCommand, Data: discordgo.ApplicationCommandInteractionData{Name: "ranks"}}
	err := errors.New("POST https://discord.com/api/webhooks/42/" + i.Token + "?wait=true failed for " + i.Token)
	if err := c.CommandError(t.Context(), i, &fakeResponder{}, err); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(c.sender.all()[0].Options.Embeds)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{string(body), c.logs.Lines(slog.LevelError)[0].Error.Error()} {
		if strings.Contains(text, i.Token) || !strings.Contains(text, "[redacted]") {
			t.Errorf("unsafe error report %q", text)
		}
	}
}

func TestCommandLogDuringGuildUpdates(t *testing.T) {
	state := discordgo.NewState()
	c := &Cog{guilds: state}
	update := func() {
		if err := state.GuildAdd(&discordgo.Guild{ID: "1", Name: "Example", Icon: "icon"}); err != nil {
			t.Error(err)
		}
	}
	update()
	inter := &discordgo.Interaction{GuildID: "1", ID: "1", Type: discordgo.InteractionApplicationCommand,
		User: &discordgo.User{ID: "2"}, Data: discordgo.ApplicationCommandInteractionData{Name: "ranks"}}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			update()
		}
	})
	for range 1000 {
		if footer := c.CommandLogEmbed(inter).Footer; footer == nil || footer.Text != "Example (1)" {
			t.Error("wrong guild in command log")
			break
		}
	}
	wg.Wait()
}
