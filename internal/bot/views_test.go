package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// commandInteraction returns a command interaction from user 1, as a view's
// owner.
func (tb *testBot) commandInteraction(t *testing.T) *Interaction {
	t.Helper()
	var raw discordgo.InteractionCreate
	if err := json.Unmarshal([]byte(slashJSON("ranks", `[]`)), &raw); err != nil {
		t.Fatal(err)
	}
	return newInteraction(tb.Bot, raw.Interaction)
}

// press feeds a button press on message 77 from a user.
func (tb *testBot) press(t *testing.T, id string, userID string, customID string) {
	t.Helper()
	tb.interaction(t, fmt.Sprintf(`{"id":%q,"application_id":"5","type":3,"token":"tok%s","guild_id":"9",
		"member":{"user":{"id":%q}},"message":{"id":"77","channel_id":"3"},
		"data":{"custom_id":%q,"component_type":2}}`, id, id, userID, customID))
}

func TestViewLayoutFollowsDisnakeRows(t *testing.T) {
	previous := &Button{Style: discordgo.PrimaryButton, Emoji: &discordgo.ComponentEmoji{Name: "⬅️"}, Row: Row(0)}
	next := &Button{Style: discordgo.PrimaryButton, Emoji: &discordgo.ComponentEmoji{Name: "➡️"}, Row: Row(0)}
	link := &Button{Label: "View Raw Data", URL: "https://api.ragingenby.dev/items/x"}
	menu := &Select{Placeholder: "Pick"}
	view, err := NewView(link, previous, menu, next)
	if err != nil {
		t.Fatal(err)
	}
	rows := view.Components()
	if len(rows) != 2 {
		t.Fatalf("%d rows", len(rows))
	}
	first := rows[0].(discordgo.ActionsRow).Components
	second := rows[1].(discordgo.ActionsRow).Components
	// Row 0 holds both arrows and the link, which found space there.
	if len(first) != 3 || len(second) != 1 {
		t.Fatalf("rows %d and %d", len(first), len(second))
	}
	if first[2].(buttonComponent).Style != discordgo.LinkButton || first[2].(buttonComponent).CustomID != "" {
		t.Fatalf("link %+v", first[2])
	}
	if len(previous.CustomID) != 32 || previous.CustomID == next.CustomID {
		t.Fatalf("custom ids %q %q", previous.CustomID, next.CustomID)
	}
	full, _ := NewView()
	for range 5 {
		if err := full.Add(&Select{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := full.Add(&Button{}); err == nil || err.Error() != "could not find open space for item" {
		t.Fatalf("error %v", err)
	}
	if err := full.Add(&Button{Row: Row(0)}); err == nil || err.Error() != "item would not fit at row 0 (6 > 5 width)" {
		t.Fatalf("error %v", err)
	}
}

func TestOwnedViewRejectsOtherUsers(t *testing.T) {
	tb := newTestBot(t)
	pressed := make(chan string, 2)
	button := &Button{Callback: func(_ context.Context, inter *Interaction) error {
		pressed <- inter.User().ID
		return inter.UpdateMessage(context.Background(), Message{Embeds: []*discordgo.MessageEmbed{{Title: "Page 2"}}})
	}}
	owner := tb.commandInteraction(t)
	view, err := NewOwnedView(owner, button)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Reply(context.Background(), Message{Embeds: []*discordgo.MessageEmbed{{Title: "Page 1"}}, View: view.View}); err != nil {
		t.Fatal(err)
	}
	reply := tb.api.find("POST", "/interactions/100/tok/callback")[0].json(t)
	components := reply["data"].(map[string]any)["components"].([]any)
	if len(components) != 1 {
		t.Fatalf("components %v", components)
	}

	tb.press(t, "200", "2", button.CustomID)
	rejection := tb.api.wait(t, "POST", "/interactions/200/tok200/callback").json(t)
	data := rejection["data"].(map[string]any)
	embed := data["embeds"].([]any)[0].(map[string]any)
	if rejection["type"].(float64) != 4 || data["flags"].(float64) != 64 ||
		embed["title"] != "Not your interaction!" || embed["description"] != "You cannot interact with another user's buttons." {
		t.Fatalf("rejection %v", rejection)
	}

	tb.press(t, "201", "1", button.CustomID)
	if got := <-pressed; got != "1" {
		t.Fatalf("pressed by %s", got)
	}
	update := tb.api.wait(t, "POST", "/interactions/201/tok201/callback").json(t)
	updateData := update["data"].(map[string]any)
	if update["type"].(float64) != 7 || updateData["embeds"].([]any)[0].(map[string]any)["title"] != "Page 2" {
		t.Fatalf("update %v", update)
	}
	// An edit leaves out what it does not change.
	if _, ok := updateData["content"]; ok {
		t.Fatalf("update sent content: %v", updateData)
	}
	if _, ok := updateData["components"]; ok {
		t.Fatalf("update sent components: %v", updateData)
	}
	if len(pressed) != 0 {
		t.Fatal("the other user's press ran the callback")
	}
}

func TestOwnedViewTimeoutDisablesButtonsWithTheNewestToken(t *testing.T) {
	tb := newTestBot(t)
	owner := tb.commandInteraction(t)
	button := &Button{}
	link := &Button{URL: "https://example.com"}
	menu := &Select{}
	view, err := NewOwnedView(owner, button, link, menu)
	if err != nil {
		t.Fatal(err)
	}
	view.Timeout = 50 * time.Millisecond
	newer := newInteraction(tb.Bot, &discordgo.Interaction{ID: "300", AppID: "5", Token: "newer", Type: discordgo.InteractionMessageComponent})
	view.SetMessageInteraction(newer)
	if err := owner.Reply(context.Background(), Message{View: view.View}); err != nil {
		t.Fatal(err)
	}
	edit := tb.api.wait(t, "PATCH", "/webhooks/5/newer/messages/@original").json(t)
	if !view.IsFinished() || !button.Disabled || menu.Disabled {
		t.Fatalf("finished %v button %v select %v", view.IsFinished(), button.Disabled, menu.Disabled)
	}
	rows := edit["components"].([]any)
	first := rows[0].(map[string]any)["components"].([]any)[0].(map[string]any)
	if first["disabled"] != true {
		t.Fatalf("edit %v", edit)
	}
	// A finished view ignores presses.
	var calls atomic.Int32
	button.Callback = func(context.Context, *Interaction) error { calls.Add(1); return nil }
	tb.press(t, "301", "1", button.CustomID)
	time.Sleep(30 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("a timed out view ran a callback")
	}
}

// A slow page load in one press does not delay the acknowledgment of a
// second press or the rejection of another user's press. disnake ran each
// press as its own task, and the soul view defers before its page lock.
// Discord fails an interaction that gets no response within 3 seconds.
func TestASlowCallbackDoesNotDelayOtherPresses(t *testing.T) {
	tb := newTestBot(t)
	release := make(chan struct{})
	started := make(chan string, 4)
	button := &Button{Callback: func(ctx context.Context, inter *Interaction) error {
		if err := inter.Defer(ctx, DeferOptions{}); err != nil {
			return err
		}
		started <- inter.ID
		// The database and Mojang lookups of a soul page.
		<-release
		return nil
	}}
	owner := tb.commandInteraction(t)
	view, err := NewOwnedView(owner, button)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Reply(context.Background(), Message{Embeds: []*discordgo.MessageEmbed{{Title: "p"}}, View: view.View}); err != nil {
		t.Fatal(err)
	}
	defer close(release)
	tb.press(t, "200", "1", button.CustomID)
	<-started
	tb.press(t, "201", "1", button.CustomID)
	tb.press(t, "202", "2", button.CustomID)
	deadline := time.After(time.Second)
	for {
		acknowledged := len(tb.api.find("POST", "/interactions/201/tok201/callback")) > 0
		rejected := len(tb.api.find("POST", "/interactions/202/tok202/callback")) > 0
		if acknowledged && rejected {
			return
		}
		select {
		case <-tb.api.notify:
		case <-deadline:
			t.Fatalf("after 1s: second press acknowledged=%v, other user's press rejected=%v", acknowledged, rejected)
		}
	}
}

// The timeout handler still waits for a running callback, so OnTimeout and
// a callback never change the view's buttons at the same time.
func TestTheTimeoutWaitsForARunningCallback(t *testing.T) {
	tb := newTestBot(t)
	release := make(chan struct{})
	started := make(chan struct{})
	var running, overlap atomic.Bool
	var timeouts atomic.Int32
	button := &Button{Callback: func(context.Context, *Interaction) error {
		running.Store(true)
		close(started)
		<-release
		running.Store(false)
		return nil
	}}
	view, err := NewView(button)
	if err != nil {
		t.Fatal(err)
	}
	view.Timeout = 30 * time.Millisecond
	view.OnTimeout = func(context.Context) {
		overlap.Store(running.Load())
		timeouts.Add(1)
	}
	tb.views.add(view, "")
	tb.press(t, "600", "1", button.CustomID)
	<-started
	waitFor(t, "the view to time out", view.IsFinished)
	time.Sleep(30 * time.Millisecond)
	if timeouts.Load() != 0 {
		t.Fatal("OnTimeout ran while the callback was running")
	}
	close(release)
	waitFor(t, "OnTimeout", func() bool { return timeouts.Load() == 1 })
	if overlap.Load() {
		t.Fatal("OnTimeout overlapped the callback")
	}
}

func TestEachPressRefreshesTheTimeout(t *testing.T) {
	tb := newTestBot(t)
	var timeouts atomic.Int32
	button := &Button{}
	view, err := NewView(button)
	if err != nil {
		t.Fatal(err)
	}
	view.Timeout = 120 * time.Millisecond
	view.OnTimeout = func(context.Context) { timeouts.Add(1) }
	tb.views.add(view, "")
	for i := range 4 {
		time.Sleep(60 * time.Millisecond)
		tb.press(t, fmt.Sprint(400+i), "1", button.CustomID)
	}
	if timeouts.Load() != 0 || view.IsFinished() {
		t.Fatal("the view timed out while in use")
	}
	waitFor(t, "timeout", func() bool { return timeouts.Load() == 1 })
	view.Stop()
	if timeouts.Load() != 1 {
		t.Fatal("on timeout ran twice")
	}
}

func TestCallbackErrorsAreReportedToTheUser(t *testing.T) {
	tb := newTestBot(t)
	owner := tb.commandInteraction(t)
	button := &Button{Callback: func(context.Context, *Interaction) error { return errors.New("broken page") }}
	view, err := NewOwnedView(owner, button)
	if err != nil {
		t.Fatal(err)
	}
	tb.views.add(view.View, "77")
	tb.press(t, "500", "1", button.CustomID)
	reply := tb.api.wait(t, "POST", "/interactions/500/tok500/callback").json(t)
	embed := reply["data"].(map[string]any)["embeds"].([]any)[0].(map[string]any)
	if embed["title"] != "Unknown Error" || embed["description"] != "An error occurred while processing your command. Please contact @ragingenby for support." {
		t.Fatalf("reply %v", reply)
	}
	if !hasMessage(tb.logs, slog.LevelError, "A view or modal callback failed.") {
		t.Fatal("not logged")
	}
}

func TestButtonClicksReachHooksAndFixedIDViews(t *testing.T) {
	tb := newTestBot(t)
	clicks := make(chan string, 1)
	tb.OnButtonClick(func(_ context.Context, inter *Interaction) error {
		clicks <- inter.CustomID()
		return inter.Defer(context.Background(), DeferOptions{Ephemeral: true, WithMessage: true})
	})
	lore := &Button{Label: "View Lore", Style: discordgo.PrimaryButton, CustomID: "view_lore|abc"}
	view, err := NewView(lore)
	if err != nil {
		t.Fatal(err)
	}
	tb.views.add(view, "")
	tb.press(t, "600", "2", "view_lore|abc")
	if got := <-clicks; got != "view_lore|abc" {
		t.Fatalf("custom id %q", got)
	}
	deferred := tb.api.wait(t, "POST", "/interactions/600/tok600/callback").json(t)
	if deferred["type"].(float64) != 5 || deferred["data"].(map[string]any)["flags"].(float64) != 64 {
		t.Fatalf("defer %v", deferred)
	}
}

func TestDeferTypesFollowDisnake(t *testing.T) {
	tb := newTestBot(t)
	tests := []struct {
		kind discordgo.InteractionType
		opts DeferOptions
		want string
	}{
		{discordgo.InteractionApplicationCommand, DeferOptions{}, `{"type":5,"data":{"flags":0}}`},
		{discordgo.InteractionApplicationCommand, DeferOptions{Ephemeral: true}, `{"type":5,"data":{"flags":64}}`},
		{discordgo.InteractionMessageComponent, DeferOptions{}, `{"type":6}`},
		{discordgo.InteractionModalSubmit, DeferOptions{}, `{"type":5,"data":{"flags":0}}`},
	}
	for i, test := range tests {
		inter := newInteraction(tb.Bot, &discordgo.Interaction{ID: fmt.Sprint(700 + i), Token: "t", Type: test.kind})
		if err := inter.Defer(context.Background(), test.opts); err != nil {
			t.Fatal(err)
		}
		body := tb.api.find("POST", fmt.Sprintf("/interactions/%d/t/callback", 700+i))[0].Body
		var got, want any
		_ = json.Unmarshal(body, &got)
		_ = json.Unmarshal([]byte(test.want), &want)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("case %d: %s, want %s", i, body, test.want)
		}
		if !inter.ResponseDone() || inter.Defer(context.Background(), test.opts) != ErrAlreadyResponded {
			t.Errorf("case %d: second response allowed", i)
		}
	}
}

func TestSendUsesAFollowupAfterTheResponse(t *testing.T) {
	tb := newTestBot(t)
	inter := tb.commandInteraction(t)
	if err := inter.Send(context.Background(), Message{Content: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := inter.Send(context.Background(), Message{Content: "second", Ephemeral: true}); err != nil {
		t.Fatal(err)
	}
	followups := tb.api.find("POST", "/webhooks/5/tok")
	if len(tb.api.find("POST", "/interactions/100/tok/callback")) != 1 || len(followups) != 1 {
		t.Fatalf("requests %+v", tb.api.all())
	}
	body := followups[0].json(t)
	if body["content"] != "second" || body["flags"].(float64) != 64 {
		t.Fatalf("followup %v", body)
	}
}

func TestModalSubmitRunsTheCallbackAndKeepsAnUnansweredModal(t *testing.T) {
	tb := newTestBot(t)
	owner := tb.commandInteraction(t)
	pages := make(chan string, 2)
	answer := false
	modal := NewModal("Go to page", &discordgo.TextInput{
		CustomID: "goto_page", Label: "Page Number", Style: discordgo.TextInputShort,
		Placeholder: "Enter page number", MinLength: 1, MaxLength: 6, Required: true,
	})
	modal.Callback = func(ctx context.Context, inter *Interaction) error {
		pages <- inter.TextValues()["goto_page"]
		if !answer {
			return nil
		}
		return inter.UpdateMessage(ctx, Message{Embeds: []*discordgo.MessageEmbed{{Title: "Page"}}})
	}
	if err := owner.SendModal(context.Background(), modal); err != nil {
		t.Fatal(err)
	}
	shown := tb.api.find("POST", "/interactions/100/tok/callback")[0].json(t)
	data := shown["data"].(map[string]any)
	if shown["type"].(float64) != 9 || data["title"] != "Go to page" || data["custom_id"] != modal.CustomID {
		t.Fatalf("modal %v", shown)
	}
	submit := func(id string) {
		tb.interaction(t, fmt.Sprintf(`{"id":%q,"application_id":"5","type":5,"token":"tok%s","guild_id":"9",
			"member":{"user":{"id":"1"}},"message":{"id":"77","channel_id":"3"},
			"data":{"custom_id":%q,"components":[{"type":1,"components":[{"type":4,"custom_id":"goto_page","value":"3"}]}]}}`, id, id, modal.CustomID))
	}
	submit("801")
	if got := <-pages; got != "3" {
		t.Fatalf("page %q", got)
	}
	// Not answered: the modal stays open and listening.
	waitFor(t, "modal kept", func() bool {
		modal.mu.Lock()
		defer modal.mu.Unlock()
		return modal.timer != nil
	})
	answer = true
	submit("802")
	<-pages
	waitFor(t, "modal removed", func() bool {
		tb.modals.mu.Lock()
		defer tb.modals.mu.Unlock()
		return len(tb.modals.modals) == 0
	})
	// Another user's submit with the same id finds nothing.
	tb.interaction(t, fmt.Sprintf(`{"id":"803","application_id":"5","type":5,"token":"t","member":{"user":{"id":"2"}},
		"data":{"custom_id":%q,"components":[]}}`, modal.CustomID))
	time.Sleep(20 * time.Millisecond)
	if len(pages) != 0 {
		t.Fatal("a stale submit ran the callback")
	}
}

func TestModalTimeoutRemovesIt(t *testing.T) {
	tb := newTestBot(t)
	owner := tb.commandInteraction(t)
	var timeouts atomic.Int32
	modal := NewModal("Go to page")
	modal.Timeout = 30 * time.Millisecond
	modal.OnTimeout = func(context.Context) { timeouts.Add(1) }
	if err := owner.SendModal(context.Background(), modal); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "timeout", func() bool { return timeouts.Load() == 1 })
	tb.modals.mu.Lock()
	defer tb.modals.mu.Unlock()
	if len(tb.modals.modals) != 0 {
		t.Fatal("a timed out modal is still stored")
	}
}

func TestInteractionHelpers(t *testing.T) {
	tb := newTestBot(t)
	var raw discordgo.InteractionCreate
	if err := json.Unmarshal([]byte(`{"id":"1","type":2,"token":"t","user":{"id":"4"},"data":{"id":"2","name":"Execute","type":3,"target_id":"8",
		"resolved":{"messages":{"8":{"id":"8","content":"code"}}}}}`), &raw); err != nil {
		t.Fatal(err)
	}
	inter := newInteraction(tb.Bot, raw.Interaction)
	if inter.UserID() != 4 || inter.GuildIDInt() != 0 || inter.TargetMessage().Content != "code" || inter.Chain() != nil {
		t.Fatalf("helpers %d %d %v", inter.UserID(), inter.GuildIDInt(), inter.TargetMessage())
	}
	if !IsOwner(447861538095759365) || IsOwner(4) {
		t.Fatal("owner check")
	}
}

func TestEmojiOnlyButtonOmitsLabel(t *testing.T) {
	button := &Button{Emoji: &discordgo.ComponentEmoji{Name: "⬅"}, CustomID: "prev"}
	data, err := json.Marshal(button.component())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["label"]; ok {
		t.Fatalf("emoji-only button sent a label: %s", data)
	}
	if fields["type"] != float64(discordgo.ButtonComponent) || fields["custom_id"] != "prev" {
		t.Fatalf("unexpected button JSON: %s", data)
	}
}
