package delivery

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery/deliverytest"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
)

// fakeResponder records the interaction endpoints Respond uses.
type fakeResponder struct {
	done        bool
	original    *discordgo.Message
	originalErr error
	messages    []*discordgo.InteractionResponseData
	followups   []*discordgo.WebhookParams
	deletes     int
}

func (f *fakeResponder) ResponseDone() bool { return f.done }
func (f *fakeResponder) SendMessage(_ context.Context, data *discordgo.InteractionResponseData) error {
	f.messages = append(f.messages, data)
	f.done = true
	return nil
}
func (f *fakeResponder) OriginalResponse(context.Context) (*discordgo.Message, error) {
	return f.original, f.originalErr
}
func (f *fakeResponder) DeleteOriginal(context.Context) error {
	f.deletes++
	return nil
}
func (f *fakeResponder) Followup(_ context.Context, params *discordgo.WebhookParams) (*discordgo.Message, error) {
	f.followups = append(f.followups, params)
	return &discordgo.Message{}, nil
}

func TestResponseUsesTheRightInteractionEndpoint(t *testing.T) {
	for _, done := range []bool{false, true} {
		embed := &discordgo.MessageEmbed{Title: "Error"}
		inter := &fakeResponder{done: done, original: &discordgo.Message{Flags: discordgo.MessageFlagsLoading}}
		if err := Respond(context.Background(), inter, embed, true); err != nil {
			t.Fatal(err)
		}
		if done {
			if len(inter.messages) != 0 || len(inter.followups) != 1 || inter.followups[0].Embeds[0] != embed || inter.followups[0].Flags != discordgo.MessageFlagsEphemeral {
				t.Fatalf("done: messages %d followups %+v", len(inter.messages), inter.followups)
			}
		} else if len(inter.followups) != 0 || len(inter.messages) != 1 || inter.messages[0].Embeds[0] != embed || inter.messages[0].Flags != discordgo.MessageFlagsEphemeral {
			t.Fatalf("not done: messages %+v followups %d", inter.messages, len(inter.followups))
		}
		// A private followup has to remove the public "thinking" message.
		want := 0
		if done {
			want = 1
		}
		if inter.deletes != want {
			t.Fatalf("done %v: %d deletes, want %d", done, inter.deletes, want)
		}
	}
}

func TestPublicFollowupKeepsThePlaceholder(t *testing.T) {
	inter := &fakeResponder{done: true, original: &discordgo.Message{Flags: discordgo.MessageFlagsLoading}}
	if err := Respond(context.Background(), inter, &discordgo.MessageEmbed{}, false); err != nil {
		t.Fatal(err)
	}
	if inter.deletes != 0 || inter.followups[0].Flags != 0 {
		t.Fatalf("deletes %d flags %d", inter.deletes, inter.followups[0].Flags)
	}
}

func TestPlaceholderErrorsDoNotStopTheFollowup(t *testing.T) {
	inter := &fakeResponder{done: true, originalErr: deliverytest.RESTError(404, 10008, "Unknown Message")}
	if err := Respond(context.Background(), inter, &discordgo.MessageEmbed{}, true); err != nil {
		t.Fatal(err)
	}
	if len(inter.followups) != 1 {
		t.Fatal("no followup")
	}
}

func TestSendErrorIsPrivate(t *testing.T) {
	inter := &fakeResponder{}
	if err := SendError(context.Background(), inter, "Invalid Item", "No item has that ID."); err != nil {
		t.Fatal(err)
	}
	got := inter.messages[0]
	if got.Flags != discordgo.MessageFlagsEphemeral || got.Embeds[0].Title != "Invalid Item" || got.Embeds[0].Description != "No item has that ID." {
		t.Fatalf("sent %+v %+v", got, got.Embeds[0])
	}
}

func newDeliverer(t *testing.T, discord Discord) (*Deliverer, *logtest.Recorder, string) {
	t.Helper()
	dir := t.TempDir()
	logs, logger := logtest.New()
	return New(discord, dir, logger), logs, dir
}

func TestThreadSendFailureIsLoggedAndReturnsNil(t *testing.T) {
	discord := deliverytest.NewDiscord(deliverytest.TextChannel(1, ""), deliverytest.Thread(2, 1, ""))
	discord.FailSends(deliverytest.RESTError(403, 0, "No access"))
	deliverer, logs, _ := newDeliverer(t, discord)
	message, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 2, Content: "test"})
	if message != nil || err != nil {
		t.Fatalf("got %v, %v", message, err)
	}
	if got := logs.Messages(slog.LevelError); !reflect.DeepEqual(got, []string{"Cannot send to channel 1 or thread 2."}) {
		t.Fatalf("errors %q", got)
	}
	if attempts := discord.Attempts(); len(attempts) != 1 || attempts[0].ChannelID != 2 {
		t.Fatalf("attempts %+v", attempts)
	}
}

func TestExternalGuildForbiddenLogsWarningAndSignalsPermanentError(t *testing.T) {
	discord := deliverytest.NewDiscord(deliverytest.TextChannel(1, "999999999999999999"))
	discord.FailSends(deliverytest.Forbidden())
	deliverer, logs, _ := newDeliverer(t, discord)
	_, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Content: "test", RaisePermanent: true})
	var permanent *PermanentError
	if !errors.As(err, &permanent) {
		t.Fatalf("error %v", err)
	}
	if err.Error() != "403 Forbidden (error code: 50013): Missing Permissions" {
		t.Fatalf("error text %q", err.Error())
	}
	lines := logs.Lines(slog.LevelDebug)
	if len(lines) != 1 || lines[0].Level != slog.LevelWarn {
		t.Fatalf("lines %+v", lines)
	}
	if lines[0].Message != "Cannot send to external channel 1 or thread None: 403 Forbidden (error code: 50013): Missing Permissions" {
		t.Fatalf("message %q", lines[0].Message)
	}
	// Without RaisePermanent the failure is only logged.
	discord.FailSends(deliverytest.Forbidden())
	if message, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Content: "test"}); message != nil || err != nil {
		t.Fatalf("got %v, %v", message, err)
	}
}

func TestForbiddenInTheDevServerIsAnErrorToRetry(t *testing.T) {
	discord := deliverytest.NewDiscord(deliverytest.TextChannel(1, strconv.FormatInt(constants.DevServerID, 10)))
	discord.FailSends(deliverytest.Forbidden())
	deliverer, logs, _ := newDeliverer(t, discord)
	message, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Content: "test", RaisePermanent: true})
	if message != nil || err != nil {
		t.Fatalf("got %v, %v", message, err)
	}
	if len(logs.Messages(slog.LevelError)) != 1 {
		t.Fatalf("lines %+v", logs.Lines(slog.LevelDebug))
	}
}

func TestMutedOutputIsSuppressed(t *testing.T) {
	discord := deliverytest.NewDiscord(deliverytest.TextChannel(1, ""))
	deliverer, logs, dir := newDeliverer(t, discord)
	if err := os.WriteFile(filepath.Join(dir, MutedFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !deliverer.Muted() {
		t.Fatal("not muted")
	}
	message, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Content: "direct"})
	if message != nil || err != nil || len(discord.Attempts()) != 0 {
		t.Fatalf("got %v, %v, %d sends", message, err, len(discord.Attempts()))
	}
	if got := logs.Messages(slog.LevelWarn); !reflect.DeepEqual(got, []string{"Discord output is muted; suppressed message to channel 1 (thread None)."}) {
		t.Fatalf("warnings %q", got)
	}
	if New(discord, "", nil).Muted() {
		t.Fatal("a deliverer without a storage directory is muted")
	}
}

func TestMissingTargetsAreLogged(t *testing.T) {
	tests := []struct {
		name     string
		channels []*discordgo.Channel
		channel  int64
		thread   int64
		want     string
	}{
		{"missing parent", nil, 1, 2, "Cannot find the parent channel 1."},
		{"voice parent", []*discordgo.Channel{{ID: "1", Type: discordgo.ChannelTypeGuildVoice}}, 1, 2, "Cannot find the parent channel 1."},
		{"missing thread", []*discordgo.Channel{deliverytest.TextChannel(1, "")}, 1, 2, "Cannot find channel 1 or thread 2."},
		{"missing channel", nil, 5, 0, "Cannot find channel 5 or thread None."},
		{"category", []*discordgo.Channel{{ID: "5", Type: discordgo.ChannelTypeGuildCategory}}, 5, 0, "Cannot find channel 5 or thread None."},
		{"forum without a thread", []*discordgo.Channel{{ID: "5", Type: discordgo.ChannelTypeGuildForum}}, 5, 0, "Cannot find channel 5 or thread None."},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			discord := deliverytest.NewDiscord(test.channels...)
			deliverer, logs, _ := newDeliverer(t, discord)
			message, err := deliverer.SendToChannel(context.Background(), test.channel, SendOptions{ThreadID: test.thread, Content: "x"})
			if message != nil || err != nil {
				t.Fatalf("got %v, %v", message, err)
			}
			if got := logs.Messages(slog.LevelWarn); !reflect.DeepEqual(got, []string{test.want}) {
				t.Fatalf("warnings %q", got)
			}
		})
	}
}

func TestThreadInAForumIsCachedOrFetched(t *testing.T) {
	forum := &discordgo.Channel{ID: "1", GuildID: "7", Type: discordgo.ChannelTypeGuildForum}
	discord := deliverytest.NewDiscord(forum, deliverytest.Thread(2, 1, "7"))
	deliverer, _, _ := newDeliverer(t, discord)
	if message, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 2, Content: "x"}); message == nil || err != nil {
		t.Fatalf("got %v, %v", message, err)
	}
	// A thread of another channel is not fetched as this channel's thread.
	discord.OnFetch(func(id int64) (*discordgo.Channel, error) { return deliverytest.Thread(id, 9, "7"), nil })
	if message, _ := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 3, Content: "x"}); message != nil {
		t.Fatal("sent to a thread of another channel")
	}
	discord.OnFetch(func(id int64) (*discordgo.Channel, error) { return deliverytest.Thread(id, 1, "7"), nil })
	if message, _ := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 3, Content: "x"}); message == nil {
		t.Fatal("did not send to the fetched thread")
	}
	if got := discord.Fetched(); !reflect.DeepEqual(got, []int64{3, 3}) {
		t.Fatalf("fetched %v", got)
	}
}

func TestNetworkErrorsAreReturned(t *testing.T) {
	discord := deliverytest.NewDiscord(deliverytest.TextChannel(1, ""))
	reset := errors.New("connection reset")
	discord.FailSends(reset)
	deliverer, _, _ := newDeliverer(t, discord)
	if _, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Content: "x"}); !errors.Is(err, reset) {
		t.Fatalf("error %v", err)
	}
	discord.OnFetch(func(int64) (*discordgo.Channel, error) { return nil, reset })
	if _, err := deliverer.SendToChannel(context.Background(), 5, SendOptions{Content: "x"}); !errors.Is(err, reset) {
		t.Fatalf("fetch error %v", err)
	}
}

func TestThreadFetchNetworkErrorIsReturned(t *testing.T) {
	forum := &discordgo.Channel{ID: "1", GuildID: "7", Type: discordgo.ChannelTypeGuildForum}
	discord := deliverytest.NewDiscord(forum)
	reset := errors.New("connection reset")
	discord.OnFetch(func(int64) (*discordgo.Channel, error) { return nil, reset })
	deliverer, _, _ := newDeliverer(t, discord)
	if _, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 3, Content: "x"}); !errors.Is(err, reset) {
		t.Fatalf("thread fetch error %v", err)
	}
	// An HTTP error still means the thread is missing, as in Python.
	discord.OnFetch(nil)
	if message, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 3, Content: "x"}); message != nil || err != nil {
		t.Fatalf("got %v, %v", message, err)
	}
}

func TestOtherHTTPErrorsAreLogged(t *testing.T) {
	discord := deliverytest.NewDiscord(deliverytest.TextChannel(1, "999"))
	discord.FailSends(deliverytest.Unavailable())
	deliverer, logs, _ := newDeliverer(t, discord)
	message, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Content: "x", RaisePermanent: true})
	if message != nil || err != nil || len(logs.Messages(slog.LevelError)) != 1 {
		t.Fatalf("got %v, %v, %+v", message, err, logs.Lines(slog.LevelDebug))
	}
}

func TestEmbedsAreFittedBeforeSending(t *testing.T) {
	discord := deliverytest.NewDiscord(deliverytest.TextChannel(1, ""))
	deliverer, _, _ := newDeliverer(t, discord)
	single := &discordgo.MessageEmbed{Description: strings.Repeat("d", 5000)}
	if _, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Embed: single}); err != nil {
		t.Fatal(err)
	}
	// A single embed is fitted in place, as in Python.
	if len([]rune(single.Description)) != 4096 {
		t.Fatalf("description has %d characters", len([]rune(single.Description)))
	}
	list := []*discordgo.MessageEmbed{{Description: strings.Repeat("x", 4000)}, {Description: strings.Repeat("x", 4000)}}
	if _, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{Embeds: list}); err != nil {
		t.Fatal(err)
	}
	if len(list[0].Description) != 4000 {
		t.Fatal("a list of embeds was changed in place")
	}
	sent := discord.Sent()[1].Message
	total := 0
	for _, embed := range sent.Embeds {
		total += len([]rune(embed.Description))
	}
	if total > 6000 {
		t.Fatalf("sent %d characters", total)
	}
}

func TestHTTPErrorTextMatchesDisnake(t *testing.T) {
	tests := []struct {
		err  *discordgo.RESTError
		want string
	}{
		{deliverytest.Forbidden(), "403 Forbidden (error code: 50013): Missing Permissions"},
		{deliverytest.RESTError(503, 0, "failure"), "503 Service Unavailable (error code: 0): failure"},
		{deliverytest.RESTError(500, 0, ""), "500 Internal Server Error (error code: 0)"},
	}
	for _, test := range tests {
		if got := HTTPErrorText(test.err); got != test.want {
			t.Errorf("HTTPErrorText() = %q, want %q", got, test.want)
		}
	}
}

func TestChannelSnapshotDuringGatewayUpdates(t *testing.T) {
	state := discordgo.NewState()
	if err := state.GuildAdd(&discordgo.Guild{ID: "1"}); err != nil {
		t.Fatal(err)
	}
	session := SessionDiscord{Session: &discordgo.Session{State: state}}
	update := func(name string) {
		if err := state.ChannelAdd(&discordgo.Channel{ID: "2", GuildID: "1", Name: name, Type: discordgo.ChannelTypeGuildText}); err != nil {
			t.Error(err)
		}
	}
	update("first")
	first := session.Channel(2)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			update("changed")
		}
	})
	for range 1000 {
		ch := session.Channel(2)
		if ch == nil || ch.ID != "2" || !isTextOrThread(ch) {
			t.Error("invalid channel snapshot")
			break
		}
	}
	wg.Wait()
	if first.Name != "first" {
		t.Error("gateway changed an earlier snapshot")
	}
}

func threadWithState(id, parentID int64, guildID string, archived, locked bool) *discordgo.Channel {
	thread := deliverytest.Thread(id, parentID, guildID)
	thread.ThreadMetadata = &discordgo.ThreadMetadata{Archived: archived, Locked: locked}
	return thread
}

func boolValue(p *bool) (value bool, set bool) {
	if p == nil {
		return false, false
	}
	return *p, true
}

func TestArchivedOrLockedThreadIsReopenedBeforeSending(t *testing.T) {
	tests := []struct {
		name         string
		cached       bool
		asChannel    bool
		archived     bool
		locked       bool
		wantEdit     bool
		wantArchived bool
		wantLocked   bool
	}{
		{"archived cached", true, false, true, false, true, true, false},
		{"locked cached", true, false, false, true, true, false, true},
		{"archived and locked cached", true, false, true, true, true, true, true},
		{"active cached", true, false, false, false, false, false, false},
		{"archived and locked fetched", false, false, true, true, true, true, true},
		{"archived and locked subscribed channel", false, true, true, true, true, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			forum := &discordgo.Channel{ID: "1", GuildID: "7", Type: discordgo.ChannelTypeGuildForum}
			thread := threadWithState(2, 1, "7", test.archived, test.locked)
			var channels []*discordgo.Channel
			if !test.asChannel {
				channels = append(channels, forum)
			}
			if test.cached {
				channels = append(channels, thread)
			}
			discord := deliverytest.NewDiscord(channels...)
			if !test.cached {
				discord.OnFetch(func(id int64) (*discordgo.Channel, error) {
					if id == 2 {
						return thread, nil
					}
					return nil, deliverytest.RESTError(404, 10003, "Unknown Channel")
				})
			}
			var order []string
			discord.OnEdit(func(id int64, edit *discordgo.ChannelEdit) (*discordgo.Channel, error) {
				order = append(order, "edit")
				return thread, nil
			})
			discord.OnSend(func(channelID int64, message *discordgo.MessageSend) (*discordgo.Message, error) {
				order = append(order, "send")
				return &discordgo.Message{}, nil
			})
			deliverer, logs, _ := newDeliverer(t, discord)
			channelID, threadID := int64(1), int64(2)
			if test.asChannel {
				channelID, threadID = 2, 0
			}
			msg, err := deliverer.SendToChannel(context.Background(), channelID, SendOptions{ThreadID: threadID, Content: "alert"})
			if msg == nil || err != nil {
				t.Fatalf("got %v, %v", msg, err)
			}
			if len(logs.Lines(slog.LevelWarn)) != 0 {
				t.Fatalf("unexpected warnings %+v", logs.Lines(slog.LevelWarn))
			}
			edits := discord.Edited()
			if !test.wantEdit {
				if len(edits) != 0 {
					t.Fatalf("unexpected edits %+v", edits)
				}
				if !reflect.DeepEqual(order, []string{"send"}) {
					t.Fatalf("order %v, want [send]", order)
				}
				return
			}
			if !reflect.DeepEqual(order, []string{"edit", "send"}) {
				t.Fatalf("order %v, want [edit send]", order)
			}
			if len(edits) != 1 || edits[0].ChannelID != 2 {
				t.Fatalf("edits %+v", edits)
			}
			archivedVal, archivedSet := boolValue(edits[0].Edit.Archived)
			lockedVal, lockedSet := boolValue(edits[0].Edit.Locked)
			if archivedSet != test.wantArchived || (archivedSet && archivedVal) {
				t.Fatalf("archived = (%v, %v), want (false, %v)", archivedVal, archivedSet, test.wantArchived)
			}
			if lockedSet != test.wantLocked || (lockedSet && lockedVal) {
				t.Fatalf("locked = (%v, %v), want (false, %v)", lockedVal, lockedSet, test.wantLocked)
			}
		})
	}
}

func TestLockedAndArchivedThreadFallsBackToUnarchiveThenUnlock(t *testing.T) {
	forum := &discordgo.Channel{ID: "1", GuildID: "7", Type: discordgo.ChannelTypeGuildForum}
	thread := threadWithState(2, 1, "7", true, true)
	discord := deliverytest.NewDiscord(forum, thread)
	discord.OnEdit(func(id int64, edit *discordgo.ChannelEdit) (*discordgo.Channel, error) {
		if edit.Archived != nil && edit.Locked != nil {
			return nil, deliverytest.RESTError(400, discordgo.ErrCodePerformedOperationOnArchivedThread, "Thread is archived")
		}
		return thread, nil
	})
	deliverer, logs, _ := newDeliverer(t, discord)
	msg, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 2, Content: "alert"})
	if msg == nil || err != nil {
		t.Fatalf("got %v, %v", msg, err)
	}
	if len(logs.Lines(slog.LevelWarn)) != 0 {
		t.Fatalf("unexpected warnings %+v", logs.Lines(slog.LevelWarn))
	}
	edits := discord.Edited()
	if len(edits) != 3 {
		t.Fatalf("got %d edits, want 3: %+v", len(edits), edits)
	}
	if edits[1].Edit.Archived == nil || *edits[1].Edit.Archived || edits[1].Edit.Locked != nil {
		t.Fatalf("second edit = %+v, want archived=false only", edits[1].Edit)
	}
	if edits[2].Edit.Locked == nil || *edits[2].Edit.Locked || edits[2].Edit.Archived != nil {
		t.Fatalf("third edit = %+v, want locked=false only", edits[2].Edit)
	}
}

func TestThreadReopenHTTPErrorLogsWarningAndStillAttemptsSend(t *testing.T) {
	forum := &discordgo.Channel{ID: "1", GuildID: "999", Type: discordgo.ChannelTypeGuildForum}
	thread := threadWithState(2, 1, "999", true, false)
	discord := deliverytest.NewDiscord(forum, thread)
	discord.OnEdit(func(int64, *discordgo.ChannelEdit) (*discordgo.Channel, error) {
		return nil, deliverytest.Forbidden()
	})
	discord.FailSends(deliverytest.RESTError(400, discordgo.ErrCodePerformedOperationOnArchivedThread, "Thread is archived"))
	deliverer, logs, _ := newDeliverer(t, discord)
	msg, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 2, Content: "alert"})
	if msg != nil || err != nil {
		t.Fatalf("got %v, %v", msg, err)
	}
	lines := logs.Lines(slog.LevelDebug)
	if len(lines) != 2 || lines[0].Level != slog.LevelWarn || lines[0].Message != "Cannot unarchive thread 2: 403 Forbidden (error code: 50013): Missing Permissions" ||
		lines[1].Level != slog.LevelError || lines[1].Message != "Cannot send to channel 1 or thread 2." {
		t.Fatalf("lines %+v", lines)
	}
	if len(discord.Edited()) != 1 {
		t.Fatalf("edits = %d, want 1", len(discord.Edited()))
	}
	if len(discord.Attempts()) != 1 {
		t.Fatalf("attempts = %d, want 1", len(discord.Attempts()))
	}
}

func TestThreadReopenNetworkErrorIsReturnedWithoutSending(t *testing.T) {
	forum := &discordgo.Channel{ID: "1", GuildID: "7", Type: discordgo.ChannelTypeGuildForum}
	thread := threadWithState(2, 1, "7", true, false)
	discord := deliverytest.NewDiscord(forum, thread)
	reset := errors.New("connection reset")
	discord.OnEdit(func(int64, *discordgo.ChannelEdit) (*discordgo.Channel, error) {
		return nil, reset
	})
	deliverer, _, _ := newDeliverer(t, discord)
	if _, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 2, Content: "alert"}); !errors.Is(err, reset) {
		t.Fatalf("error %v, want %v", err, reset)
	}
	if len(discord.Attempts()) != 0 {
		t.Fatalf("attempts = %d, want 0", len(discord.Attempts()))
	}
}

func TestStaleCachedThreadIsReopenedAfterClosedSendError(t *testing.T) {
	forum := &discordgo.Channel{ID: "1", GuildID: "7", Type: discordgo.ChannelTypeGuildForum}
	cached := threadWithState(2, 1, "7", false, false)
	fresh := threadWithState(2, 1, "7", true, true)
	discord := deliverytest.NewDiscord(forum, cached)
	discord.OnFetch(func(id int64) (*discordgo.Channel, error) {
		return fresh, nil
	})
	discord.FailSends(deliverytest.RESTError(400, discordgo.ErrCodePerformedOperationOnArchivedThread, "Thread is archived"), nil)
	deliverer, logs, _ := newDeliverer(t, discord)
	msg, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 2, Content: "alert"})
	if msg == nil || err != nil {
		t.Fatalf("got %v, %v", msg, err)
	}
	if len(logs.Lines(slog.LevelWarn)) != 0 {
		t.Fatalf("unexpected warnings %+v", logs.Lines(slog.LevelWarn))
	}
	edits := discord.Edited()
	if len(edits) != 1 || edits[0].ChannelID != 2 || edits[0].Edit.Archived == nil || *edits[0].Edit.Archived || edits[0].Edit.Locked == nil || *edits[0].Edit.Locked {
		t.Fatalf("edits %+v", edits)
	}
	if len(discord.Attempts()) != 2 || len(discord.Sent()) != 1 {
		t.Fatalf("attempts %d sent %d", len(discord.Attempts()), len(discord.Sent()))
	}
}

func TestStaleCachedLockedThreadReopenFailureDoesNotRetrySend(t *testing.T) {
	forum := &discordgo.Channel{ID: "1", GuildID: "7", Type: discordgo.ChannelTypeGuildForum}
	cached := threadWithState(2, 1, "7", false, false)
	discord := deliverytest.NewDiscord(forum, cached)
	discord.OnEdit(func(int64, *discordgo.ChannelEdit) (*discordgo.Channel, error) {
		return nil, deliverytest.Forbidden()
	})
	discord.FailSends(deliverytest.RESTError(400, discordgo.ErrCodeThreadIsLocked, "Thread is locked"))
	deliverer, logs, _ := newDeliverer(t, discord)
	msg, err := deliverer.SendToChannel(context.Background(), 1, SendOptions{ThreadID: 2, Content: "alert"})
	if msg != nil || err != nil {
		t.Fatalf("got %v, %v", msg, err)
	}
	lines := logs.Lines(slog.LevelDebug)
	if len(lines) != 2 || lines[0].Level != slog.LevelWarn || lines[0].Message != "Cannot unlock thread 2: 403 Forbidden (error code: 50013): Missing Permissions" ||
		lines[1].Level != slog.LevelError || lines[1].Message != "Cannot send to channel 1 or thread 2." {
		t.Fatalf("lines %+v", lines)
	}
	if len(discord.Attempts()) != 1 {
		t.Fatalf("attempts = %d, want 1", len(discord.Attempts()))
	}
}
