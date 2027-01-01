package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
)

var devServer = strconv.FormatInt(constants.DevServerID, 10)
var patronRole = strconv.FormatInt(constants.PatronRole, 10)

func patronInteraction(owners map[discordgo.ApplicationIntegrationType]string) *discordgo.Interaction {
	return &discordgo.Interaction{
		User:                         &discordgo.User{ID: "1"},
		AuthorizingIntegrationOwners: owners,
	}
}

func TestGuildInstalledCommandsDoNotNeedAPatronCheck(t *testing.T) {
	tb := newTestBot(t)
	tests := []map[discordgo.ApplicationIntegrationType]string{
		nil,
		{discordgo.ApplicationIntegrationGuildInstall: "1"},
		// A server install authorizes a command installed both ways.
		{discordgo.ApplicationIntegrationUserInstall: "1", discordgo.ApplicationIntegrationGuildInstall: "2"},
	}
	for _, owners := range tests {
		if err := patronCheck(context.Background(), tb.Session, patronInteraction(owners)); err != nil {
			t.Fatalf("owners %v: %v", owners, err)
		}
	}
	// The dev server is not cached, so reaching it would have failed.
	if len(tb.api.all()) != 0 {
		t.Fatalf("requests %+v", tb.api.all())
	}
}

func TestUserInstalledCommandsKeepThePatronRoleCheck(t *testing.T) {
	tb := newTestBot(t)
	if err := tb.Session.State.GuildAdd(&discordgo.Guild{ID: devServer}); err != nil {
		t.Fatal(err)
	}
	if err := tb.Session.State.MemberAdd(&discordgo.Member{GuildID: devServer, User: &discordgo.User{ID: "1"}}); err != nil {
		t.Fatal(err)
	}
	for _, owners := range []map[discordgo.ApplicationIntegrationType]string{
		{discordgo.ApplicationIntegrationUserInstall: "1"},
		// A guild id of 0 means the bot's DMs.
		{discordgo.ApplicationIntegrationUserInstall: "1", discordgo.ApplicationIntegrationGuildInstall: "0"},
	} {
		err := patronCheck(context.Background(), tb.Session, patronInteraction(owners))
		var failure *CheckFailure
		if !errors.As(err, &failure) || failure.Reason != UserNotAPatron || failure.Message != "This command requires the patron role." {
			t.Fatalf("owners %v: %v", owners, err)
		}
	}
	if err := tb.Session.State.MemberAdd(&discordgo.Member{GuildID: devServer, User: &discordgo.User{ID: "1"}, Roles: []string{patronRole}}); err != nil {
		t.Fatal(err)
	}
	if err := patronCheck(context.Background(), tb.Session, patronInteraction(map[discordgo.ApplicationIntegrationType]string{discordgo.ApplicationIntegrationUserInstall: "1"})); err != nil {
		t.Fatal(err)
	}
}

func TestPatronCheckFailures(t *testing.T) {
	owners := map[discordgo.ApplicationIntegrationType]string{discordgo.ApplicationIntegrationUserInstall: "1"}
	tb := newTestBot(t)
	err := patronCheck(context.Background(), tb.Session, patronInteraction(owners))
	var failure *CheckFailure
	if !errors.As(err, &failure) || failure.Reason != DevServerUnavailable || failure.Message != "The dev server is unavailable." {
		t.Fatalf("no dev server: %v", err)
	}
	if err := tb.Session.State.GuildAdd(&discordgo.Guild{ID: devServer}); err != nil {
		t.Fatal(err)
	}
	memberPath := "/guilds/" + devServer + "/members/1"
	tests := []struct {
		status  int
		body    any
		reason  CheckReason
		message string
	}{
		{http.StatusNotFound, map[string]any{"code": 10007, "message": "Unknown Member"}, UserNotInDevServer, "Join the dev server to use this command."},
		{http.StatusInternalServerError, "oops", DevServerUnavailable, "Cannot check the patron role in the dev server."},
		{http.StatusOK, map[string]any{"user": map[string]any{"id": "1"}, "roles": []string{}}, UserNotAPatron, "This command requires the patron role."},
	}
	for _, test := range tests {
		tb.api.on("GET "+memberPath, func(apiRequest) apiResponse { return apiResponse{Status: test.status, Body: test.body} })
		err := patronCheck(context.Background(), tb.Session, patronInteraction(owners))
		var failure *CheckFailure
		if !errors.As(err, &failure) || failure.Reason != test.reason || failure.Message != test.message {
			t.Fatalf("status %d: %v", test.status, err)
		}
	}
	tb.api.on("GET "+memberPath, func(apiRequest) apiResponse {
		return apiResponse{Body: map[string]any{"user": map[string]any{"id": "1"}, "roles": []string{patronRole}}}
	})
	if err := patronCheck(context.Background(), tb.Session, patronInteraction(owners)); err != nil {
		t.Fatal(err)
	}
}

func TestSlashCommandRunsHooksChecksParentAndSubcommand(t *testing.T) {
	tb := newTestBot(t)
	var mu sync.Mutex
	var calls []string
	record := func(name string) HandlerFunc {
		return func(ctx context.Context, inter *Interaction) error {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, name+fmt.Sprint(inter.Chain())+inter.Options()["query"].StringValue())
			return nil
		}
	}
	done := make(chan struct{})
	err := tb.AddCommand(&Command{
		Definition: &discordgo.ApplicationCommand{Name: "itemdb", Description: "x"},
		Handler:    record("parent"),
		Subcommands: map[string]HandlerFunc{"search": func(ctx context.Context, inter *Interaction) error {
			defer close(done)
			return record("search")(ctx, inter)
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tb.AddCommand(&Command{Definition: &discordgo.ApplicationCommand{Name: "itemdb", Type: discordgo.ChatApplicationCommand}}); err == nil {
		t.Fatal("a duplicate command was added")
	}
	var used atomic.Int32
	tb.OnCommand(discordgo.ChatApplicationCommand, func(context.Context, *Interaction) error { used.Add(1); return nil })
	tb.interaction(t, slashJSON("itemdb", `[{"name":"search","type":1,"options":[{"name":"query","type":3,"value":"abc"}]}]`))
	<-done
	waitFor(t, "hook", func() bool { return used.Load() == 1 })
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(calls, []string{"parent[search]abc", "search[search]abc"}) {
		t.Fatalf("calls %q", calls)
	}
}

func TestFailedCheckGoesToTheErrorHookAndSkipsTheHandler(t *testing.T) {
	tb := newTestBot(t)
	var ran atomic.Bool
	if err := tb.AddCommand(&Command{
		Definition: &discordgo.ApplicationCommand{Name: "ranks"},
		Handler:    func(context.Context, *Interaction) error { ran.Store(true); return nil },
	}); err != nil {
		t.Fatal(err)
	}
	var used atomic.Int32
	tb.OnCommand(discordgo.ChatApplicationCommand, func(context.Context, *Interaction) error { used.Add(1); return nil })
	errs := make(chan error, 1)
	tb.OnCommandError(discordgo.ChatApplicationCommand, func(_ context.Context, _ *Interaction, err error) error {
		errs <- err
		return nil
	})
	// A user install in a DM with no dev server cached.
	raw := `{"id":"100","application_id":"5","type":2,"token":"tok","user":{"id":"1"},
		"authorizing_integration_owners":{"1":"1"},"data":{"id":"50","name":"ranks","type":1}}`
	tb.interaction(t, raw)
	err := <-errs
	var failure *CheckFailure
	if !errors.As(err, &failure) || failure.Reason != DevServerUnavailable {
		t.Fatalf("error %v", err)
	}
	if ran.Load() {
		t.Fatal("the handler ran")
	}
	// The command hook runs before the checks, so it logs blocked uses too.
	waitFor(t, "hook", func() bool { return used.Load() == 1 })
}

func TestHandlerErrorsAndPanicsGoToTheErrorHook(t *testing.T) {
	tb := newTestBot(t)
	boom := errors.New("boom")
	if err := tb.AddCommand(&Command{
		Definition:  &discordgo.ApplicationCommand{Name: "itemdb"},
		Subcommands: map[string]HandlerFunc{"bad": func(context.Context, *Interaction) error { return boom }, "panic": func(context.Context, *Interaction) error { panic("oops") }},
	}); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	tb.OnCommandError(discordgo.ChatApplicationCommand, func(_ context.Context, _ *Interaction, err error) error {
		errs <- err
		return nil
	})
	tb.interaction(t, slashJSON("itemdb", `[{"name":"bad","type":1}]`))
	err := <-errs
	var invoke *InvokeError
	if !errors.As(err, &invoke) || !errors.Is(err, boom) {
		t.Fatalf("error %v", err)
	}
	tb.interaction(t, slashJSON("itemdb", `[{"name":"panic","type":1}]`))
	err = <-errs
	var panicked *PanicError
	if !errors.As(err, &panicked) || panicked.Value != "oops" {
		t.Fatalf("error %v", err)
	}
}

func TestErrorsWithoutAHookAreLoggedLikeDisnake(t *testing.T) {
	tb := newTestBot(t)
	if err := tb.AddCommand(&Command{
		Definition: &discordgo.ApplicationCommand{Name: "Execute", Type: discordgo.MessageApplicationCommand},
		Handler:    func(context.Context, *Interaction) error { return errors.New("boom") },
	}); err != nil {
		t.Fatal(err)
	}
	raw := `{"id":"100","application_id":"5","type":2,"token":"tok","user":{"id":"1"},
		"data":{"id":"50","name":"Execute","type":3,"target_id":"7"}}`
	tb.interaction(t, raw)
	waitFor(t, "log", func() bool {
		return hasMessage(tb.logs, slog.LevelError, "Ignoring exception in message command 'Execute':")
	})
	// An unknown command is ignored.
	tb.interaction(t, slashJSON("nothing", `[]`))
}

func TestUnknownGuildCommandIsDeletedAndAnswered(t *testing.T) {
	tb := newTestBot(t)
	tb.appID.Store("5")
	tb.api.on("PUT /applications/5/guilds/9/commands", func(apiRequest) apiResponse { return apiResponse{Body: []any{}} })
	raw := `{"id":"100","application_id":"5","type":2,"token":"tok","guild_id":"9","member":{"user":{"id":"1"}},
		"data":{"id":"50","name":"old","type":1,"guild_id":"9"}}`
	tb.interaction(t, raw)
	reply := tb.api.wait(t, "POST", "/interactions/100/tok/callback")
	put := tb.api.find("PUT", "/applications/5/guilds/9/commands")
	if len(put) != 1 || string(put[0].Body) != "[]\n" && string(put[0].Body) != "[]" {
		t.Fatalf("overwrite %+v", put)
	}
	body := reply.json(t)
	data := body["data"].(map[string]any)
	want := "This command has just been synced. More information about this: https://docs.disnake.dev/page/ext/commands/additional_info.html#unknown-commands."
	if body["type"].(float64) != 4 || data["content"] != want || data["flags"].(float64) != 64 {
		t.Fatalf("reply %v", body)
	}

	// When the overwrite fails, the reply says so.
	tb2 := newTestBot(t)
	tb2.appID.Store("5")
	tb2.api.on("PUT /applications/5/guilds/9/commands", func(apiRequest) apiResponse {
		return apiResponse{Status: 403, Body: map[string]any{"code": 50001, "message": "Missing Access"}}
	})
	tb2.interaction(t, raw)
	reply = tb2.api.wait(t, "POST", "/interactions/100/tok/callback")
	want = "This command could not be processed. Additionally, an error occurred when trying to sync commands. More information about this: https://docs.disnake.dev/page/ext/commands/additional_info.html#unknown-commands."
	if got := reply.json(t)["data"].(map[string]any)["content"]; got != want {
		t.Fatalf("content %q", got)
	}
}

func TestAutocompleteRoutesTheFocusedOption(t *testing.T) {
	tb := newTestBot(t)
	if err := tb.AddCommand(&Command{
		Definition: &discordgo.ApplicationCommand{Name: "ranks"},
		Autocomplete: map[string]AutocompleteFunc{"watch player": func(_ context.Context, _ *Interaction, value string) ([]*discordgo.ApplicationCommandOptionChoice, error) {
			return StringChoices([]string{value + "1", value + "2"}), nil
		}},
	}); err != nil {
		t.Fatal(err)
	}
	raw := `{"id":"101","application_id":"5","type":4,"token":"tok","user":{"id":"1"},
		"data":{"id":"50","name":"ranks","type":1,"options":[{"name":"watch","type":1,"options":[{"name":"player","type":3,"value":"Rag","focused":true}]}]}}`
	tb.interaction(t, raw)
	reply := tb.api.wait(t, "POST", "/interactions/101/tok/callback").json(t)
	if reply["type"].(float64) != 8 {
		t.Fatalf("reply %v", reply)
	}
	choices := reply["data"].(map[string]any)["choices"].([]any)
	if len(choices) != 2 || choices[0].(map[string]any)["value"] != "Rag1" {
		t.Fatalf("choices %v", choices)
	}
}

func TestAutocompleteErrorsAreLoggedAsAFailedEvent(t *testing.T) {
	tb := newTestBot(t)
	if err := tb.AddCommand(&Command{
		Definition: &discordgo.ApplicationCommand{Name: "ranks"},
		Autocomplete: map[string]AutocompleteFunc{"player": func(context.Context, *Interaction, string) ([]*discordgo.ApplicationCommandOptionChoice, error) {
			return nil, errors.New("lookup failed")
		}},
	}); err != nil {
		t.Fatal(err)
	}
	tb.interaction(t, `{"id":"101","application_id":"5","type":4,"token":"tok","user":{"id":"1"},
		"data":{"id":"50","name":"ranks","type":1,"options":[{"name":"player","type":3,"value":"x","focused":true}]}}`)
	waitFor(t, "log", func() bool {
		return hasMessage(tb.logs, slog.LevelError, "The on_application_command_autocomplete event failed.")
	})
}

// loadFixtureCommands reads the disnake command bodies that the Python tests
// keep in tests/fixtures/commands.json.
func loadFixtureCommands(t *testing.T) ([]json.RawMessage, []*discordgo.ApplicationCommand) {
	t.Helper()
	data, err := os.ReadFile("../../tests/fixtures/commands.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	var commands []*discordgo.ApplicationCommand
	if err := json.Unmarshal(data, &commands); err != nil {
		t.Fatal(err)
	}
	return raw, commands
}

func TestPayloadMatchesDisnakeToDict(t *testing.T) {
	raw, commands := loadFixtureCommands(t)
	if len(commands) != 2 {
		t.Fatalf("%d commands", len(commands))
	}
	for i, command := range commands {
		got, err := Payload(command)
		if err != nil {
			t.Fatal(err)
		}
		var want, have any
		if err := json.Unmarshal(raw[i], &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(got, &have); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(have, want) {
			t.Fatalf("%s payload differs\n got %s\nwant %s", command.Name, got, raw[i])
		}
	}
	// A message command from the code without install types or contexts.
	got, err := Payload(&discordgo.ApplicationCommand{Name: "Execute", Type: discordgo.MessageApplicationCommand})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":3,"name":"Execute","default_member_permissions":null,"default_permission":true,"nsfw":false,"integration_types":[0],"contexts":null,"dm_permission":true}`
	if string(got) != want {
		t.Fatalf("payload %s", got)
	}
}

// apiCommand turns a code definition into what the API returns for it.
func apiCommand(t *testing.T, definition *discordgo.ApplicationCommand, id string, guildID string) map[string]any {
	t.Helper()
	payload, err := Payload(definition)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatal(err)
	}
	out["id"] = id
	out["application_id"] = "5"
	out["version"] = "1"
	if guildID != "" {
		out["guild_id"] = guildID
		delete(out, "integration_types")
		delete(out, "contexts")
	}
	return out
}

func TestSyncOverwritesOnlyWhatChanged(t *testing.T) {
	_, fixture := loadFixtureCommands(t)
	tb := newTestBot(t)
	tb.appID.Store("5")
	for _, definition := range fixture {
		if err := tb.AddCommand(&Command{Definition: definition}); err != nil {
			t.Fatal(err)
		}
	}
	execute := &discordgo.ApplicationCommand{Name: "Execute", Type: discordgo.MessageApplicationCommand}
	if err := tb.AddCommand(&Command{Definition: execute, GuildIDs: []int64{constants.DevServerID}}); err != nil {
		t.Fatal(err)
	}
	globalPath := "/applications/5/commands"
	guildPath := "/applications/5/guilds/" + devServer + "/commands"
	tb.api.on("GET "+globalPath, func(apiRequest) apiResponse {
		return apiResponse{Body: []any{apiCommand(t, fixture[0], "11", ""), apiCommand(t, fixture[1], "12", "")}}
	})
	tb.api.on("GET "+guildPath, func(apiRequest) apiResponse {
		return apiResponse{Body: []any{apiCommand(t, execute, "13", devServer)}}
	})
	tb.SyncCommands(context.Background())
	if puts := len(tb.api.find("PUT", globalPath)) + len(tb.api.find("PUT", guildPath)); puts != 0 {
		t.Fatalf("%d overwrites with no changes", puts)
	}
	if !tb.knownGuildCommand(constants.DevServerID, "13") {
		t.Fatal("the guild command cache is empty")
	}

	// A changed description, a removed command, and a missing guild command.
	changed := apiCommand(t, fixture[0], "11", "")
	changed["description"] = "old"
	tb.api.on("GET "+globalPath, func(apiRequest) apiResponse {
		return apiResponse{Body: []any{changed, apiCommand(t, &discordgo.ApplicationCommand{Name: "gone", Description: "x"}, "14", "")}}
	})
	tb.api.on("GET "+guildPath, func(apiRequest) apiResponse { return apiResponse{Body: []any{}} })
	tb.api.on("PUT "+globalPath, func(request apiRequest) apiResponse { return apiResponse{Body: json.RawMessage(request.Body)} })
	tb.api.on("PUT "+guildPath, func(apiRequest) apiResponse {
		return apiResponse{Body: []any{apiCommand(t, execute, "15", devServer)}}
	})
	tb.SyncCommands(context.Background())
	puts := tb.api.find("PUT", globalPath)
	if len(puts) != 1 {
		t.Fatalf("%d global overwrites", len(puts))
	}
	var sent []map[string]any
	if err := json.Unmarshal(puts[0].Body, &sent); err != nil {
		t.Fatal(err)
	}
	// disnake sends unchanged, new, then edited commands. "gone" is deleted.
	if len(sent) != 2 || sent[0]["name"] != "ranks" || sent[1]["name"] != "itemdb" {
		t.Fatalf("sent %v", sent)
	}
	if len(tb.api.find("PUT", guildPath)) != 1 || !tb.knownGuildCommand(constants.DevServerID, "15") {
		t.Fatal("the guild command was not synced")
	}
}

func TestSyncFailureIsAWarning(t *testing.T) {
	tb := newTestBot(t)
	tb.appID.Store("5")
	if err := tb.AddCommand(&Command{Definition: &discordgo.ApplicationCommand{Name: "ranks", Description: "x"}}); err != nil {
		t.Fatal(err)
	}
	tb.api.on("GET /applications/5/commands", func(apiRequest) apiResponse { return apiResponse{Body: []any{}} })
	tb.api.on("PUT /applications/5/commands", func(apiRequest) apiResponse {
		return apiResponse{Status: 400, Body: map[string]any{"code": 50035, "message": "Invalid Form Body"}}
	})
	tb.api.on("GET /applications/5/guilds/9/commands", func(apiRequest) apiResponse { return apiResponse{Body: []any{}} })
	tb.api.on("PUT /applications/5/guilds/9/commands", func(apiRequest) apiResponse {
		return apiResponse{Status: 403, Body: map[string]any{"code": 50001, "message": "Missing Access"}}
	})
	if err := tb.AddCommand(&Command{Definition: &discordgo.ApplicationCommand{Name: "Execute", Type: discordgo.MessageApplicationCommand}, GuildIDs: []int64{9}}); err != nil {
		t.Fatal(err)
	}
	tb.SyncCommands(context.Background())
	// Python's warnings module printed these to stderr, not to disnake.log.
	if lines := tb.logs.Lines(slog.LevelWarn); len(lines) != 0 {
		t.Fatalf("logged %+v", lines)
	}
	lines := strings.Split(strings.TrimSuffix(tb.warnings.String(), "\n"), "\n")
	if len(lines) != 2 ||
		!strings.HasPrefix(lines[0], "SyncWarning: Failed to overwrite global commands due to ") || !strings.Contains(lines[0], "Invalid Form Body") ||
		!strings.HasPrefix(lines[1], "SyncWarning: Failed to overwrite commands in <Guild id=9> due to ") || !strings.Contains(lines[1], "Missing Access") {
		t.Fatalf("stderr %q", tb.warnings.String())
	}
}

func TestCommandsEqualFollowsDisnake(t *testing.T) {
	all := &[]discordgo.ApplicationIntegrationType{0, 1}
	contexts := &[]discordgo.InteractionContextType{0, 1, 2}
	local := &discordgo.ApplicationCommand{Name: "x", Description: "d", IntegrationTypes: all, Contexts: contexts,
		Options: []*discordgo.ApplicationCommandOption{{Name: "n", Description: "d", Type: 4, Choices: []*discordgo.ApplicationCommandOptionChoice{{Name: "a", Value: 1}}}}}
	remote := func(change func(*discordgo.ApplicationCommand)) *discordgo.ApplicationCommand {
		payload, _ := Payload(local)
		var command discordgo.ApplicationCommand
		if err := json.Unmarshal(payload, &command); err != nil {
			t.Fatal(err)
		}
		if change != nil {
			change(&command)
		}
		return &command
	}
	if !commandsEqual(local, remote(nil)) {
		t.Fatal("a round trip is not equal")
	}
	tests := map[string]func(*discordgo.ApplicationCommand){
		"description":      func(c *discordgo.ApplicationCommand) { c.Description = "other" },
		"install types":    func(c *discordgo.ApplicationCommand) { c.IntegrationTypes = &[]discordgo.ApplicationIntegrationType{0} },
		"no install types": func(c *discordgo.ApplicationCommand) { c.IntegrationTypes = nil },
		"contexts":         func(c *discordgo.ApplicationCommand) { c.Contexts = nil },
		"choice value":     func(c *discordgo.ApplicationCommand) { c.Options[0].Choices[0].Value = 2.0 },
		"required":         func(c *discordgo.ApplicationCommand) { c.Options[0].Required = true },
		"default permission": func(c *discordgo.ApplicationCommand) {
			f := false
			c.DefaultPermission = &f
		},
	}
	for name, change := range tests {
		if commandsEqual(local, remote(change)) {
			t.Errorf("%s: still equal", name)
		}
	}
	// Guild commands ignore install types and contexts.
	if !commandsEqual(local, remote(func(c *discordgo.ApplicationCommand) {
		c.GuildID = "9"
		c.IntegrationTypes = nil
		c.Contexts = nil
	})) {
		t.Fatal("a guild command compared global fields")
	}
}

func TestPatronCheckDuringMemberUpdates(t *testing.T) {
	tb := newTestBot(t)
	state := tb.Session.State
	if err := state.GuildAdd(&discordgo.Guild{ID: devServer}); err != nil {
		t.Fatal(err)
	}
	update := func() {
		if err := state.MemberAdd(&discordgo.Member{GuildID: devServer, User: &discordgo.User{ID: "1"}, Roles: []string{patronRole}}); err != nil {
			t.Error(err)
		}
	}
	update()
	inter := patronInteraction(map[discordgo.ApplicationIntegrationType]string{discordgo.ApplicationIntegrationUserInstall: "1"})
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			update()
		}
	})
	for range 1000 {
		if err := patronCheck(t.Context(), tb.Session, inter); err != nil {
			t.Error(err)
			break
		}
	}
	wg.Wait()
}

func TestInteractionRateLimitKeysAreBoundedAndTokenFree(t *testing.T) {
	tb := newTestBot(t)
	ctx := t.Context()
	for n := range 3 * interactionBucketCount {
		id := strconv.Itoa(n)
		i := newInteraction(tb.Bot, &discordgo.Interaction{
			ID: id, AppID: "42", Token: "test-token-" + id, Type: discordgo.InteractionApplicationCommand,
		})
		if err := i.Defer(ctx, DeferOptions{}); err != nil {
			t.Fatal(err)
		}
		files := func() []*discordgo.File {
			if n%2 == 0 {
				return nil
			}
			return []*discordgo.File{{Name: "note.txt", Reader: strings.NewReader("test attachment")}}
		}
		if msg, err := i.Followup(ctx, &discordgo.WebhookParams{Content: "hello", Files: files()}); err != nil || msg.ID != "1" {
			t.Fatalf("followup got %v, %v", msg, err)
		}
		if _, err := i.OriginalResponse(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := i.EditOriginal(ctx, &discordgo.WebhookEdit{Files: files()}); err != nil {
			t.Fatal(err)
		}
		if err := i.DeleteOriginal(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// discordgo does not expose the size of its bucket map.
	limiter := tb.Session.Ratelimiter
	limiter.Lock()
	defer limiter.Unlock()
	keys := reflect.ValueOf(limiter).Elem().FieldByName("buckets").MapKeys()
	if len(keys) > 2*interactionBucketCount {
		t.Fatalf("retained %d rate-limit buckets", len(keys))
	}
	for _, key := range keys {
		if strings.Contains(key.String(), "test-token-") {
			t.Fatal("a rate-limit bucket retained an interaction token")
		}
	}
}

func TestFailedSyncDoesNotClearConfiguredGuildCommands(t *testing.T) {
	tb := newTestBot(t)
	tb.appID.Store("5")
	const path = "/applications/5/guilds/9/commands"
	if err := tb.AddCommand(&Command{
		Definition: &discordgo.ApplicationCommand{Name: "Execute", Type: discordgo.MessageApplicationCommand},
		GuildIDs:   []int64{9},
		Handler: func(ctx context.Context, i *Interaction) error {
			return i.Reply(ctx, Message{Content: "ran", Ephemeral: true})
		},
	}); err != nil {
		t.Fatal(err)
	}
	fail := func(apiRequest) apiResponse { return apiResponse{Status: 503, Body: "{}"} }
	tb.api.on("GET "+path, fail)
	tb.api.on("PUT "+path, fail)
	tb.SyncCommands(t.Context())
	tb.api.on("PUT "+path, func(apiRequest) apiResponse { return apiResponse{Body: "[]"} })
	tb.interaction(t, `{"id":"100","application_id":"5","type":2,"token":"tok","guild_id":"9","member":{"user":{"id":"1"}},
		"data":{"id":"50","name":"Execute","type":3,"target_id":"7","guild_id":"9"}}`)
	reply := tb.api.wait(t, "POST", "/interactions/100/tok/callback")
	if reply.json(t)["data"].(map[string]any)["content"] != "ran" {
		t.Fatal("valid command did not run")
	}
	for _, put := range tb.api.find("PUT", path) {
		if strings.TrimSpace(string(put.Body)) == "[]" {
			t.Fatal("sync wiped configured guild commands")
		}
	}
}
