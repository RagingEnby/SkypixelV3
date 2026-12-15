package embeds

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

func TestBroadcastObeysTheTenEmbedLimit(t *testing.T) {
	var list []*discordgo.MessageEmbed
	for i := range 23 {
		list = append(list, &discordgo.MessageEmbed{Title: strconv.Itoa(i)})
	}
	built := BroadcastAll(subscriptions.Channels{{ID: 1, Ping: "ping"}}, list, true)
	var sizes []int
	var contents []string
	for _, alert := range built {
		sizes = append(sizes, len(alert.Embeds))
		contents = append(contents, *alert.Content)
	}
	if !reflect.DeepEqual(sizes, []int{10, 10, 3}) {
		t.Fatalf("batch sizes %v", sizes)
	}
	// Only the first message pings, so one broadcast pings once.
	if !reflect.DeepEqual(contents, []string{"ping", "", ""}) {
		t.Fatalf("contents %q", contents)
	}
}

func TestLongEmbedFitsDiscordLimits(t *testing.T) {
	embed := &discordgo.MessageEmbed{Title: strings.Repeat("t", 300), Description: strings.Repeat("d", 5000)}
	for range 30 {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: strings.Repeat("n", 300), Value: strings.Repeat("v", 2000), Inline: true})
	}
	Fit(embed)
	if Len(embed) > MaxLength || runeLen(embed.Title) > MaxTitle || runeLen(embed.Description) > MaxDescription || len(embed.Fields) > MaxFields {
		t.Fatalf("len %d title %d description %d fields %d", Len(embed), runeLen(embed.Title), runeLen(embed.Description), len(embed.Fields))
	}
	for _, field := range embed.Fields {
		if runeLen(field.Value) > MaxFieldValue {
			t.Fatalf("field value has %d characters", runeLen(field.Value))
		}
	}
}

func TestCutCodeBlocksStayClosed(t *testing.T) {
	embed := &discordgo.MessageEmbed{
		Description: "```\n" + strings.Repeat("d", 5000) + "```",
		Fields:      []*discordgo.MessageEmbedField{{Name: "Attributes", Value: "```\n" + strings.Repeat("v", 2000) + "```"}},
	}
	Fit(embed)
	small := &discordgo.MessageEmbed{Description: "```\n" + strings.Repeat("d", 5000) + "```"}
	FitTo(small, 3000)
	for _, text := range []string{embed.Description, embed.Fields[0].Value, small.Description} {
		if !strings.HasSuffix(text, "```") || strings.Count(text, "```")%2 != 0 {
			t.Fatalf("open code block in %q", text[max(0, len(text)-20):])
		}
	}
	if runeLen(embed.Fields[0].Value) > MaxFieldValue || Len(small) > 3000 {
		t.Fatalf("field %d, small %d", runeLen(embed.Fields[0].Value), Len(small))
	}
}

func TestTruncateKeepsClosedCodeBlocksAndPlainText(t *testing.T) {
	tests := []struct {
		text  string
		limit int
		want  string
	}{
		{"```a``` bcdef", 9, "```a``` b"},
		{"abcdef", 3, "abc"},
		{"abc", 3, "abc"},
		{"😀😀😀😀", 2, "😀😀"},
	}
	for _, test := range tests {
		if got := Truncate(test.text, test.limit); got != test.want {
			t.Errorf("Truncate(%q, %d) = %q, want %q", test.text, test.limit, got, test.want)
		}
	}
}

func TestBroadcastSplitsLargeEmbedsWithoutCuttingText(t *testing.T) {
	var list []*discordgo.MessageEmbed
	for range 3 {
		list = append(list, &discordgo.MessageEmbed{Description: strings.Repeat("x", 4000)})
	}
	built := BroadcastAll(subscriptions.Channels{{ID: 1, Ping: "ping"}}, list, true)
	var lengths []int
	for _, alert := range built {
		lengths = append(lengths, TotalLen(alert.Embeds))
	}
	if !reflect.DeepEqual(lengths, []int{4000, 4000, 4000}) {
		t.Fatalf("lengths %v", lengths)
	}
}

func TestBroadcastWithoutPingSendsEmptyContentToEveryChannel(t *testing.T) {
	built := Broadcast(subscriptions.Channels{{ID: 1, Ping: "a"}, {ID: 2, Ping: "b"}}, &discordgo.MessageEmbed{Title: "Alert"}, false)
	var ids []int64
	for _, alert := range built {
		ids = append(ids, alert.ChannelID)
		if *alert.Content != "" || alert.Embeds[0].Title != "Alert" {
			t.Fatalf("alert %+v", alert)
		}
	}
	if !reflect.DeepEqual(ids, []int64{1, 2}) {
		t.Fatalf("channels %v", ids)
	}
	// Each channel gets its own copy, so the outbox can trim them apart.
	if built[0].Embeds[0] == built[1].Embeds[0] {
		t.Fatal("alerts share an embed")
	}
}

func TestBroadcastWithoutAnEmbedSendsThePing(t *testing.T) {
	built := Broadcast(subscriptions.Channels{{ID: 1, Ping: "a"}}, nil, true)
	if len(built) != 1 || *built[0].Content != "a" || len(built[0].Embeds) != 0 {
		t.Fatalf("built %+v", built)
	}
	if got := BroadcastAll(subscriptions.Channels{{ID: 1, Ping: "a"}}, nil, true); len(got) != 0 {
		t.Fatalf("an empty list built %d alerts", len(got))
	}
}

func TestCombinedEmbedsFitWithoutChangingCachedEmbeds(t *testing.T) {
	list := []*discordgo.MessageEmbed{
		{Description: strings.Repeat("x", 4000), Fields: []*discordgo.MessageEmbedField{{Name: "Attributes", Value: strings.Repeat("v", 1000)}}},
		{Description: strings.Repeat("x", 4000)},
	}
	result := FitAll(list)
	if TotalLen(result) > MaxLength {
		t.Fatalf("total %d", TotalLen(result))
	}
	if list[0].Fields[0].Value != strings.Repeat("v", 1000) || list[0].Description != strings.Repeat("x", 4000) {
		t.Fatal("FitAll changed the original embeds")
	}
}

func TestCombinedEmbedsHandleLongTitlesAndFooters(t *testing.T) {
	var list []*discordgo.MessageEmbed
	for range 10 {
		list = append(list, &discordgo.MessageEmbed{
			Title:  strings.Repeat("t", 256),
			Author: &discordgo.MessageEmbedAuthor{Name: strings.Repeat("a", 256)},
			Footer: &discordgo.MessageEmbedFooter{Text: strings.Repeat("f", 2048)},
		})
	}
	if total := TotalLen(FitAll(list)); total > MaxLength {
		t.Fatalf("total %d", total)
	}
}

func TestMakeErrorAndFooter(t *testing.T) {
	embed := MakeError("Unknown Error", "line one", 2)
	if embed.Title != "Unknown Error" || embed.Description != "line one\n2" || embed.Color != 0xFF5555 || embed.Type != discordgo.EmbedTypeRich {
		t.Fatalf("embed %+v", embed)
	}
	if embed.Footer == nil || embed.Footer.IconURL != constants.OwnerPFP || !slices.Contains(constants.CreditFooters[:], embed.Footer.Text) {
		t.Fatalf("footer %+v", embed.Footer)
	}
	if MakeError("Title").Description != "" {
		t.Fatal("an error without lines has a description")
	}
}

func TestLenStripsPythonWhitespace(t *testing.T) {
	embed := &discordgo.MessageEmbed{
		Title:       "  ab  ",
		Description: "\x1ccd\x1f",
		Fields:      []*discordgo.MessageEmbedField{{Name: " e ", Value: "\tf\n"}},
		Footer:      &discordgo.MessageEmbedFooter{Text: "😀"},
		Author:      &discordgo.MessageEmbedAuthor{Name: "é"},
	}
	if got := Len(embed); got != 8 {
		t.Fatalf("Len() = %d, want 8", got)
	}
}

// Golden cases from internal/embeds/testdata/gen_golden.py, which runs the
// Python embed_utils and alerts code.
type goldenCases struct {
	Truncate []struct {
		Text  string `json:"text"`
		Limit int    `json:"limit"`
		Want  string `json:"want"`
	} `json:"truncate"`
	Fit []struct {
		Embed     *discordgo.MessageEmbed `json:"embed"`
		MaxLength int                     `json:"max_length"`
		Want      *discordgo.MessageEmbed `json:"want"`
		WantLen   int                     `json:"want_len"`
	} `json:"fit"`
	FitAll []struct {
		Embeds []*discordgo.MessageEmbed `json:"embeds"`
		Want   []*discordgo.MessageEmbed `json:"want"`
	} `json:"fit_all"`
	BroadcastAll []struct {
		Embeds []*discordgo.MessageEmbed `json:"embeds"`
		Ping   bool                      `json:"ping"`
		Want   []struct {
			ChannelID int64                     `json:"channel_id"`
			Content   string                    `json:"content"`
			Embeds    []*discordgo.MessageEmbed `json:"embeds"`
		} `json:"want"`
	} `json:"broadcast_all"`
}

func loadGolden(t *testing.T) goldenCases {
	t.Helper()
	file, err := os.Open("testdata/golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	var cases goldenCases
	if err := json.NewDecoder(reader).Decode(&cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func sameEmbed(t *testing.T, got, want *discordgo.MessageEmbed) {
	t.Helper()
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("embed differs\n got: %.400s\nwant: %.400s", gotJSON, wantJSON)
	}
}

func TestGoldenAgainstPython(t *testing.T) {
	cases := loadGolden(t)
	t.Run("truncate", func(t *testing.T) {
		for i, test := range cases.Truncate {
			if got := Truncate(test.Text, test.Limit); got != test.Want {
				t.Fatalf("case %d: Truncate(%q, %d) = %q, want %q", i, test.Text, test.Limit, got, test.Want)
			}
		}
	})
	t.Run("fit", func(t *testing.T) {
		for _, test := range cases.Fit {
			got := FitTo(test.Embed, test.MaxLength)
			sameEmbed(t, got, test.Want)
			if Len(got) != test.WantLen {
				t.Fatalf("Len() = %d, want %d", Len(got), test.WantLen)
			}
		}
	})
	t.Run("fit all", func(t *testing.T) {
		for _, test := range cases.FitAll {
			got := FitAll(test.Embeds)
			if len(got) != len(test.Want) {
				t.Fatalf("%d embeds, want %d", len(got), len(test.Want))
			}
			for i := range got {
				sameEmbed(t, got[i], test.Want[i])
			}
		}
	})
	t.Run("broadcast all", func(t *testing.T) {
		for _, test := range cases.BroadcastAll {
			got := BroadcastAll(subscriptions.Channels{{ID: 1, Ping: "a"}, {ID: 2, Ping: "b"}}, test.Embeds, test.Ping)
			if len(got) != len(test.Want) {
				t.Fatalf("%d alerts, want %d", len(got), len(test.Want))
			}
			for i, alert := range got {
				want := test.Want[i]
				if alert.ChannelID != want.ChannelID || *alert.Content != want.Content || len(alert.Embeds) != len(want.Embeds) {
					t.Fatalf("alert %d: %d %q %d, want %d %q %d", i, alert.ChannelID, *alert.Content, len(alert.Embeds), want.ChannelID, want.Content, len(want.Embeds))
				}
				for j := range alert.Embeds {
					sameEmbed(t, alert.Embeds[j], want.Embeds[j])
				}
			}
		}
	})
}
