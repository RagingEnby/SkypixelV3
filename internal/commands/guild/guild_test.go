package guild

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
)

// sent is one SendToChannel call.
type sent struct {
	ChannelID int64
	Options   delivery.SendOptions
}

// fakeSender records sends.
type fakeSender struct {
	mu   sync.Mutex
	sent []sent
	err  error
}

func (f *fakeSender) SendToChannel(_ context.Context, channelID int64, opts delivery.SendOptions) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sent{channelID, opts})
	return &discordgo.Message{}, f.err
}

// fakeGuilds is a server cache.
type fakeGuilds map[string]*discordgo.Guild

func (g fakeGuilds) Guild(id string) (*discordgo.Guild, error) {
	if guild, ok := g[id]; ok {
		return guild, nil
	}
	return nil, discordgo.ErrStateNotFound
}

func newCog(guilds fakeGuilds, now time.Time) (*Cog, *fakeSender, *logtest.Recorder) {
	sender := &fakeSender{}
	logs, logger := logtest.New()
	cog := New(Deps{Delivery: sender, Guilds: guilds, Logger: logger, Now: func() time.Time { return now }})
	return cog, sender, logs
}

type goldenSend struct {
	Channel int64          `json:"channel"`
	Content string         `json:"content"`
	Embed   map[string]any `json:"embed"` // the embed as disnake's to_dict gave it
}

type goldenCase struct {
	Name     string            `json:"name"`
	Kind     string            `json:"kind"`
	Now      string            `json:"now"`
	Guild    *discordgo.Guild  `json:"guild"`
	Member   *discordgo.Member `json:"member"`
	Expected *goldenSend       `json:"expected"`
}

// embedMap turns an embed into the map disnake's to_dict would give. Python
// sends "inline": false, which discordgo leaves out.
func embedMap(t *testing.T, embed *discordgo.MessageEmbed) map[string]any {
	t.Helper()
	data, err := json.Marshal(embed)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func normalize(t *testing.T, embed map[string]any) map[string]any {
	t.Helper()
	data, err := json.Marshal(embed)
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
	return out
}

func TestGoldenEmbedsMatchPython(t *testing.T) {
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no golden cases")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339Nano, tc.Now)
			if err != nil {
				t.Fatal(err)
			}
			guild := tc.Guild
			cog, sender, _ := newCog(fakeGuilds{guild.ID: guild}, now)
			ctx := context.Background()
			if tc.Member != nil {
				tc.Member.GuildID = guild.ID
			}
			switch tc.Kind {
			case "bot_join":
				err = cog.GuildJoin(ctx, guild)
			case "bot_leave":
				err = cog.GuildRemove(ctx, guild)
			case "member_join":
				err = cog.MemberJoin(ctx, tc.Member)
			case "member_leave_cached":
				// The member joined while the bot ran, so it is cached.
				cog.mu.Lock()
				cog.joined[tc.Member.User.ID] = tc.Member
				cog.mu.Unlock()
				err = cog.RawMemberRemove(ctx, &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: guild.ID, User: tc.Member.User}})
			case "member_leave_uncached":
				err = cog.RawMemberRemove(ctx, &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: guild.ID, User: tc.Member.User}})
			default:
				t.Fatalf("unknown kind %q", tc.Kind)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.Expected == nil {
				if len(sender.sent) != 0 {
					t.Fatalf("sent %+v, want nothing", sender.sent)
				}
				return
			}
			if len(sender.sent) != 1 {
				t.Fatalf("sent %d messages, want 1", len(sender.sent))
			}
			got := sender.sent[0]
			if got.ChannelID != tc.Expected.Channel {
				t.Errorf("channel %d, want %d", got.ChannelID, tc.Expected.Channel)
			}
			if got.Options.Content != tc.Expected.Content {
				t.Errorf("content %q, want %q", got.Options.Content, tc.Expected.Content)
			}
			if gotEmbed, want := embedMap(t, got.Options.Embed), normalize(t, tc.Expected.Embed); !reflect.DeepEqual(gotEmbed, want) {
				gotJSON, _ := json.Marshal(gotEmbed)
				wantJSON, _ := json.Marshal(want)
				t.Errorf("embed\n got %s\nwant %s", gotJSON, wantJSON)
			}
		})
	}
}

func devGuild() *discordgo.Guild {
	return &discordgo.Guild{ID: "1066589212348006401", Name: "Dev"}
}

// Port of MemberLogTests.test_leave_embed_shows_when_the_member_joined.
func TestLeaveEmbedShowsWhenTheMemberJoined(t *testing.T) {
	joinedAt := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	guild := devGuild()
	cog, sender, logs := newCog(fakeGuilds{guild.ID: guild}, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	member := &discordgo.Member{GuildID: guild.ID, JoinedAt: joinedAt, User: &discordgo.User{ID: "1", Username: "user", GlobalName: "User"}}
	ctx := context.Background()
	if err := cog.MemberJoin(ctx, member); err != nil {
		t.Fatal(err)
	}
	if err := cog.RawMemberRemove(ctx, &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: guild.ID, User: member.User}}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 2 {
		t.Fatalf("sent %d messages, want 2", len(sender.sent))
	}
	leave := sender.sent[1]
	if got := leave.Options.Embed.Timestamp; got != "2024-01-02T00:00:00+00:00" {
		t.Errorf("timestamp %q, want the join date", got)
	}
	if got := logs.Messages(slog.LevelInfo); !reflect.DeepEqual(got, []string{"user joined Dev", "user left Dev"}) {
		t.Errorf("logs %q", got)
	}
	// A second leave of the same user is no longer cached.
	if err := cog.RawMemberRemove(ctx, &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: guild.ID, User: member.User}}); err != nil {
		t.Fatal(err)
	}
	if got := sender.sent[2].Options.Embed.Timestamp; got != "2025-01-01T00:00:00+00:00" {
		t.Errorf("timestamp %q, want now", got)
	}
}

// Port of MemberLogTests.test_uncached_member_leave_is_still_logged.
func TestUncachedMemberLeaveIsStillLogged(t *testing.T) {
	guild := devGuild()
	cog, sender, _ := newCog(fakeGuilds{guild.ID: guild}, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	user := &discordgo.User{ID: "1", Username: "user", GlobalName: "User"}
	if err := cog.RawMemberRemove(context.Background(), &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: guild.ID, User: user}}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(sender.sent))
	}
	if got := sender.sent[0]; got.Options.Content != "<@1>" || got.ChannelID != constants.JoinLogChannel {
		t.Errorf("sent %+v", got)
	}
	if sender.sent[0].Options.Embed.Timestamp == "" {
		t.Error("the leave has no timestamp")
	}
}

func TestLeaveOfAnUncachedServerIsIgnored(t *testing.T) {
	cog, sender, _ := newCog(fakeGuilds{}, time.Now())
	user := &discordgo.User{ID: "1", Username: "user"}
	if err := cog.RawMemberRemove(context.Background(), &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: "1066589212348006401", User: user}}); err != nil {
		t.Fatal(err)
	}
	if err := cog.MemberJoin(context.Background(), &discordgo.Member{GuildID: "1066589212348006401", User: user}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 {
		t.Fatalf("sent %+v", sender.sent)
	}
}

func TestJoinsOutsideTheDevServerAreNotCached(t *testing.T) {
	other := &discordgo.Guild{ID: "5", Name: "Other"}
	cog, _, _ := newCog(fakeGuilds{other.ID: other}, time.Now())
	if err := cog.MemberJoin(context.Background(), &discordgo.Member{GuildID: other.ID, User: &discordgo.User{ID: "1"}}); err != nil {
		t.Fatal(err)
	}
	if len(cog.joined) != 0 {
		t.Errorf("cached %v", cog.joined)
	}
}

func TestSendErrorsAreReturned(t *testing.T) {
	guild := devGuild()
	guild.Members = []*discordgo.Member{{User: &discordgo.User{ID: "99"}}}
	cog, sender, _ := newCog(fakeGuilds{guild.ID: guild}, time.Now())
	sender.err = errors.New("connection reset")
	if err := cog.GuildJoin(context.Background(), guild); err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("error %v", err)
	}
}

func TestIsoformat(t *testing.T) {
	for _, tc := range []struct {
		in   time.Time
		want string
	}{
		{time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC), "2024-05-06T07:08:09+00:00"},
		{time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC), "2024-05-06T07:08:09.123456+00:00"},
		{time.Date(2024, 5, 6, 7, 8, 9, 1000, time.FixedZone("x", 3600)), "2024-05-06T06:08:09.000001+00:00"},
		{time.Date(2024, 5, 6, 7, 8, 9, 999, time.UTC), "2024-05-06T07:08:09+00:00"},
	} {
		if got := isoformat(tc.in); got != tc.want {
			t.Errorf("isoformat(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
