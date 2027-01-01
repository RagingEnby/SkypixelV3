package subscriptions

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/config"
)

const valid = `
[[version]]
channel = 1
ping = "<@&10>"

[[fire_sale]]
channel = 2
ping = "use code rail :)"

[[rank.youtube]]
channel = 3
ping = ""

[[rank.special]]
channel = 4
ping = "<@&11>"
`

func write(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "subscriptions.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadReadsChannelsAndPings(t *testing.T) {
	loaded, err := Load(write(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Version, Channels{{1, "<@&10>"}}) {
		t.Errorf("version %v", loaded.Version)
	}
	if !reflect.DeepEqual(loaded.FireSale, Channels{{2, "use code rail :)"}}) {
		t.Errorf("fire_sale %v", loaded.FireSale)
	}
	if len(loaded.Motd) != 0 {
		t.Errorf("motd %v", loaded.Motd)
	}
	want := Ranks{{"youtube", Channels{{3, ""}}}, {"special", Channels{{4, "<@&11>"}}}}
	if !reflect.DeepEqual(loaded.Rank, want) {
		t.Errorf("rank %v", loaded.Rank)
	}
}

func TestTheTrackedFileIsValid(t *testing.T) {
	loaded, err := Load(filepath.Join("..", "..", DefaultPath))
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Rank.Has("special") || len(loaded.Version) == 0 {
		t.Fatalf("loaded %+v", loaded)
	}
}

func TestEnvironmentVariableOverridesThePath(t *testing.T) {
	path := write(t, valid)
	t.Setenv(EnvironmentVariable, path)
	if ConfiguredPath() != path {
		t.Fatalf("ConfiguredPath() = %q", ConfiguredPath())
	}
	loaded, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Version, Channels{{1, "<@&10>"}}) {
		t.Fatalf("version %v", loaded.Version)
	}
	if err := os.Unsetenv(EnvironmentVariable); err != nil {
		t.Fatal(err)
	}
	if ConfiguredPath() != DefaultPath {
		t.Fatalf("ConfiguredPath() = %q", ConfiguredPath())
	}
}

func TestMissingFileNamesThePathAndVariable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skypixel-missing-subscriptions.toml")
	_, err := Load(path)
	var configErr *config.Error
	if !errors.As(err, &configErr) || !strings.Contains(configErr.Message, "SKYPIXEL_SUBSCRIPTIONS") || !strings.Contains(configErr.Message, path) {
		t.Fatalf("Load() error = %v", err)
	}
}

func TestInvalidTOMLIsAConfigurationError(t *testing.T) {
	_, err := Load(write(t, "[[version]\n"))
	var configErr *config.Error
	if !errors.As(err, &configErr) || !strings.Contains(configErr.Message, "not valid TOML") {
		t.Fatalf("Load() error = %v", err)
	}
}

func TestValidation(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		message string
	}{
		{
			"channel id must be an integer",
			"[[version]]\nchannel = \"1\"\nping = \"\"\n[[rank.special]]\nchannel = 4\nping = \"\"\n",
			"version[0]: channel must be a positive integer channel ID, got '1'",
		},
		{"channel id must not be a boolean", "[[zone]]\nchannel = true\nping = \"\"\n", "zone[0]: channel must be a positive integer channel ID, got True."},
		{"channel id must not be a float", "[[zone]]\nchannel = 1.0\nping = \"\"\n", "zone[0]: channel must be a positive integer channel ID, got 1.0."},
		{"channel id must be positive", "[[zone]]\nchannel = 0\nping = \"\"\n", "zone[0]: channel must be a positive integer channel ID, got 0."},
		{"ping must be a string", "[[rank.special]]\nchannel = 4\nping = 5\n", "rank.special[0] (channel 4): ping must be a string, got 5. Use ping = \"\" for no ping."},
		{"missing ping is an error", "[[motd]]\nchannel = 4\n", "motd[0] (channel 4): ping must be a string, got None."},
		{"rank keys must be known", "[[rank.admin]]\nchannel = 4\nping = \"\"\n", "Unknown rank keys: admin. Use events, innit, mcp, mojang, pig_plus_plus_plus, special, staff, youtube."},
		{"rank special is required", "[[rank.youtube]]\nchannel = 4\nping = \"\"\n", "rank.special is missing. Ranks without their own list use it."},
		{"unknown sections are errors", "[[versions]]\nchannel = 1\nping = \"\"\n", "Unknown sections: versions. Use version, motd, job, fire_sale, alpha, zone, rank."},
		{"unknown keys are errors", "[[job]]\nchannel = 1\nping = \"\"\nrole = 2\n", "job[0] has unknown keys: role."},
		{"section must be a list of entries", "[alpha]\nchannel = 1\n", "alpha must be a list of [[alpha]] entries, not dict."},
		{"entries must be tables", "alpha = [1]\n", "alpha[0] must be a table with channel and ping."},
		{"rank must be a table", "rank = 1\n", "rank must be a table of [[rank.<rank>]] lists."},
		{"duplicate channel in one section", "[[job]]\nchannel = 1\nping = \"a\"\n[[job]]\nchannel = 1\nping = \"b\"\n", "job[1]: channel 1 is listed twice."},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Parse(test.text, "test.toml")
			var subscriptionErr *Error
			if !errors.As(err, &subscriptionErr) {
				t.Fatalf("Parse() error = %v", err)
			}
			if !strings.HasPrefix(subscriptionErr.Message, "test.toml: ") || !strings.Contains(subscriptionErr.Message, test.message) {
				t.Fatalf("message %q, want it to contain %q", subscriptionErr.Message, test.message)
			}
		})
	}
}

func TestPythonRepr(t *testing.T) {
	local := func(name string) *time.Location { return time.FixedZone(name, 0) }
	tests := []struct {
		value any
		want  string
	}{
		{"it's", `"it's"`},
		{`say "hi"`, `'say "hi"'`},
		{"both ' and \"", `'both \' and "'`},
		{"tab\tline\n", `'tab\tline\n'`},
		{1e16, "1e+16"},
		{1e15, "1000000000000000.0"},
		{0.0001, "0.0001"},
		{0.00001, "1e-05"},
		{2.5, "2.5"},
		{[]any{int64(1), "a"}, "[1, 'a']"},
		{map[string]any{"b": int64(1), "a": true}, "{'a': True, 'b': 1}"},
		{time.Date(2024, 1, 2, 0, 0, 0, 0, local("date-local")), "datetime.date(2024, 1, 2)"},
		{time.Date(0, 1, 1, 3, 4, 5, 0, local("time-local")), "datetime.time(3, 4, 5)"},
		{time.Date(2024, 1, 2, 3, 4, 0, 0, local("datetime-local")), "datetime.datetime(2024, 1, 2, 3, 4)"},
		{time.Date(2024, 1, 2, 3, 4, 0, 0, time.UTC), "datetime.datetime(2024, 1, 2, 3, 4, tzinfo=datetime.timezone.utc)"},
	}
	for _, test := range tests {
		if got := pythonRepr(test.value, true); got != test.want {
			t.Errorf("pythonRepr(%#v) = %s, want %s", test.value, got, test.want)
		}
	}
	if got := pythonRepr(nil, false); got != "None" {
		t.Errorf("missing value repr %s", got)
	}
}

func TestChannelsMergeLikeDictUpdate(t *testing.T) {
	merged := Channels{{1, "a"}, {2, "b"}}.Merge(Channels{{2, "c"}, {3, "d"}})
	if !reflect.DeepEqual(merged, Channels{{1, "a"}, {2, "c"}, {3, "d"}}) {
		t.Fatalf("merged %v", merged)
	}
}

// fakeCache stands in for the Discord cache, like the Python Mock bot.
type fakeCache struct {
	channels    map[int64]*discordgo.Channel
	permissions map[int64]int64
	uncached    bool
	lookups     int
}

func (c *fakeCache) Channel(id int64) *discordgo.Channel {
	c.lookups++
	return c.channels[id]
}

func (c *fakeCache) GuildName(string) string { return "Guild" }

func (c *fakeCache) BotPermissions(channel *discordgo.Channel) (int64, bool) {
	if c.uncached {
		return 0, false
	}
	for id, candidate := range c.channels {
		if candidate == channel {
			return c.permissions[id], true
		}
	}
	return 0, false
}

const (
	view       = discordgo.PermissionViewChannel
	send       = discordgo.PermissionSendMessages
	embed      = discordgo.PermissionEmbedLinks
	threadSend = discordgo.PermissionSendMessagesInThreads
	allNeeded  = view | send | embed | threadSend
)

func TestProblemChannelsAreLoggedAndGoodOnesAreNot(t *testing.T) {
	text := &discordgo.Channel{Type: discordgo.ChannelTypeGuildText}
	cache := &fakeCache{
		channels: map[int64]*discordgo.Channel{
			1: text,
			3: {Type: discordgo.ChannelTypeGuildText},
			4: {Type: discordgo.ChannelTypeGuildText},
			5: {Type: discordgo.ChannelTypeDM},
		},
		permissions: map[int64]int64{1: allNeeded, 3: allNeeded &^ view, 4: allNeeded &^ (send | embed)},
	}
	config := &Subscriptions{
		Version: Channels{{1, ""}, {2, ""}},
		Alpha:   Channels{{2, ""}, {3, ""}},
		Rank:    Ranks{{"special", Channels{{4, ""}, {5, ""}}}},
	}
	var out bytes.Buffer
	CheckChannels(cache, config, slog.New(slog.NewTextHandler(&out, nil)))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("%d warnings: %s", len(lines), out.String())
	}
	logged := out.String()
	if strings.Contains(logged, "channel 1 ") {
		t.Error("a good channel was reported")
	}
	for _, want := range []string{
		"channel 2 (version, alpha): the bot cannot find it",
		"channel 3 (alpha) in Guild: missing View Channel",
		"missing Send Messages, Embed Links",
		"channel 5 (rank.special): it is not a text channel or thread",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("missing %q in %s", want, logged)
		}
	}
	if cache.lookups != 5 {
		t.Errorf("%d channel lookups, want 5", cache.lookups)
	}
}

func TestThreadsNeedSendMessagesInThreads(t *testing.T) {
	cache := &fakeCache{
		channels: map[int64]*discordgo.Channel{
			1: {Type: discordgo.ChannelTypeGuildPublicThread},
			2: {Type: discordgo.ChannelTypeGuildPrivateThread},
		},
		permissions: map[int64]int64{1: allNeeded &^ send, 2: allNeeded &^ threadSend},
	}
	config := &Subscriptions{Version: Channels{{1, ""}, {2, ""}}}
	got := ChannelProblems(cache, config)
	want := []string{"channel 2 (version) in Guild: missing Send Messages in Threads"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("problems %v", got)
	}
}

func TestUncachedBotMemberIsAProblem(t *testing.T) {
	cache := &fakeCache{channels: map[int64]*discordgo.Channel{1: {Type: discordgo.ChannelTypeGuildText}}, uncached: true}
	got := ChannelProblems(cache, &Subscriptions{Version: Channels{{1, ""}}})
	want := []string{"channel 1 (version): the bot is not cached as a member of Guild"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("problems %v", got)
	}
}

func TestResolvePermissionsMatchesDisnake(t *testing.T) {
	const guildID, botID, roleID = "100", "200", "300"
	everyone := &discordgo.Role{ID: guildID, Permissions: view | send | embed | threadSend}
	guild := &discordgo.Guild{ID: guildID, OwnerID: "999", Roles: []*discordgo.Role{everyone, {ID: roleID, Permissions: 0}}}
	member := &discordgo.Member{User: &discordgo.User{ID: botID}, Roles: []string{roleID}}
	now := time.Now()
	deny := func(id string, kind discordgo.PermissionOverwriteType, bits int64) *discordgo.PermissionOverwrite {
		return &discordgo.PermissionOverwrite{ID: id, Type: kind, Deny: bits}
	}
	tests := []struct {
		name    string
		channel *discordgo.Channel
		parent  *discordgo.Channel
		member  *discordgo.Member
		want    int64
	}{
		{"everything allowed", &discordgo.Channel{Type: discordgo.ChannelTypeGuildText}, nil, member, view | send | embed | threadSend},
		{"no view removes everything", &discordgo.Channel{Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{deny(guildID, discordgo.PermissionOverwriteTypeRole, view)}}, nil, member, 0},
		{"no send removes embed links", &discordgo.Channel{Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{deny(roleID, discordgo.PermissionOverwriteTypeRole, send)}}, nil, member, view | threadSend},
		{"member overwrite wins", &discordgo.Channel{Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{deny(botID, discordgo.PermissionOverwriteTypeMember, embed)}}, nil, member, view | send | threadSend},
		{"thread uses its parent and send in threads", &discordgo.Channel{Type: discordgo.ChannelTypeGuildPublicThread},
			&discordgo.Channel{Type: discordgo.ChannelTypeGuildText, PermissionOverwrites: []*discordgo.PermissionOverwrite{deny(guildID, discordgo.PermissionOverwriteTypeRole, threadSend)}},
			member, view | send},
		{"timed out member keeps only view", &discordgo.Channel{Type: discordgo.ChannelTypeGuildText}, nil,
			&discordgo.Member{User: member.User, Roles: member.Roles, CommunicationDisabledUntil: new(now.Add(time.Hour))}, view},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ResolvePermissions(guild, test.channel, test.parent, test.member, now); got != test.want {
				t.Fatalf("permissions %b, want %b", got, test.want)
			}
		})
	}
	admin := &discordgo.Guild{ID: guildID, Roles: []*discordgo.Role{everyone, {ID: roleID, Permissions: discordgo.PermissionAdministrator}}}
	closed := &discordgo.Channel{Type: discordgo.ChannelTypeGuildText, PermissionOverwrites: []*discordgo.PermissionOverwrite{deny(guildID, discordgo.PermissionOverwriteTypeRole, view)}}
	if got := ResolvePermissions(admin, closed, nil, member, now); got&embed == 0 {
		t.Fatal("an administrator lost a permission to an overwrite")
	}
}
