package format

import (
	"testing"
	"time"
)

// The tests in this file port the formatting cases of tests/test_utils.py and
// tests/test_contract.py. golden_test.go compares more inputs with output
// recorded from the Python functions.

// DiscordTests.test_timestamps_normalize_seconds_and_milliseconds
func TestTimestampsNormalizeSecondsAndMilliseconds(t *testing.T) {
	numbers := []struct{ value, want int64 }{
		{0, 0},
		{946684800, 946684800},
		{1700000000, 1700000000},
		{1700000000000, 1700000000},
	}
	for _, test := range numbers {
		if got := NormalizeTimestamp(test.value); got != test.want {
			t.Errorf("NormalizeTimestamp(%d) = %d, want %d", test.value, got, test.want)
		}
	}
	texts := []struct {
		value string
		want  int64
	}{
		{"1700000000000", 1700000000},
		{"1700000000000L", 1700000000},
	}
	for _, test := range texts {
		got, err := NormalizeTimestampText(test.value)
		if err != nil || got != test.want {
			t.Errorf("NormalizeTimestampText(%q) = %d, %v, want %d", test.value, got, err, test.want)
		}
	}
}

// OldDateTests.test_text_dates_are_read_as_us_eastern_time
func TestTextDatesAreReadAsUSEasternTime(t *testing.T) {
	tests := []struct {
		text string
		want time.Time
	}{
		// 4:14 PM Eastern standard time is 21:14 UTC.
		{"11/26/19 4:14 PM", time.Date(2019, 11, 26, 21, 14, 0, 0, time.UTC)},
		// Daylight time is four hours behind UTC.
		{"7/1/19 4:14 PM", time.Date(2019, 7, 1, 20, 14, 0, 0, time.UTC)},
	}
	for _, test := range tests {
		got, err := TimestampToUnix(test.text)
		if err != nil || got != test.want.Unix() {
			t.Errorf("TimestampToUnix(%q) = %d, %v, want %d", test.text, got, err, test.want.Unix())
		}
	}
}

// NumerizeTests.test_values_that_round_up_to_a_thousand_use_the_next_suffix
func TestValuesThatRoundUpToAThousandUseTheNextSuffix(t *testing.T) {
	tests := []struct {
		value int64
		want  string
	}{
		{999, "999"},
		{1000, "1K"},
		{999_994, "999.99K"},
		{999_999, "1M"},
		{999_999_999, "1B"},
		{1_234_567, "1.23M"},
		{7_500_000, "7.5M"},
		{-5000, "-5K"},
	}
	for _, test := range tests {
		if got := Numerize(test.value); got != test.want {
			t.Errorf("Numerize(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

// AnsiTests.test_minecraft_codes_become_discord_ansi_escapes
func TestMinecraftCodesBecomeDiscordANSIEscapes(t *testing.T) {
	tests := []struct{ text, want string }{
		{
			"§aHypixel §c§lSALE§r done",
			"\x1b[0;38;2;85;255;85mHypixel \x1b[0;38;2;255;85;85m\x1b[1mSALE\x1b[0m done\x1b[0m",
		},
		{"§o§mold§r", "\x1b[3m\x1b[9mold\x1b[0m\x1b[0m"},
		{"no codes", "no codes"},
	}
	for _, test := range tests {
		if got := ToANSI(test.text); got != test.want {
			t.Errorf("ToANSI(%q) = %q, want %q", test.text, got, test.want)
		}
	}
	block := ANSIBlock([]string{"§6one", "two"})
	if want := "```ansi\n\x1b[0;38;2;255;170;0mone\x1b[0m\ntwo```"; block != want {
		t.Errorf("ANSIBlock = %q, want %q", block, want)
	}
}

// AnsiTests.test_obfuscated_text_shows_as_blocks_until_a_color_or_reset
func TestObfuscatedTextShowsAsBlocksUntilAColorOrReset(t *testing.T) {
	got := ToANSI("§kab c§rd§ke§fx")
	want := "▒▒ ▒\x1b[0md▒\x1b[0;38;2;255;255;255mx\x1b[0m"
	if got != want {
		t.Errorf("ToANSI = %q, want %q", got, want)
	}
}

// ContractTests.test_display_helpers, without the rank tracker's format_rank.
func TestDisplayHelpers(t *testing.T) {
	if got := Numerize(1234567); got != "1.23M" {
		t.Errorf("Numerize = %q", got)
	}
	if got := Commaize(1234567); got != "1,234,567" {
		t.Errorf("Commaize = %q", got)
	}
	if got := CleanRankname("§c[ADMIN] &aPlayer"); got != "[ADMIN] Player" {
		t.Errorf("CleanRankname = %q", got)
	}
	if got := RemoveColorCodes("§cLIVE Q&A"); got != "LIVE Q&A" {
		t.Errorf("RemoveColorCodes = %q", got)
	}
	if got := ToANSI("LIVE Q&A"); got != "LIVE Q&A" {
		t.Errorf("ToANSI = %q", got)
	}
	if got := NormalizeTimestamp(1700000000000); got != 1700000000 {
		t.Errorf("NormalizeTimestamp = %d", got)
	}
	if got, err := TimestampToUnix("1700000000000L"); err != nil || got != 1700000000000 {
		t.Errorf("TimestampToUnix = %d, %v", got, err)
	}
}

func TestTimestampErrorsKeepThePythonMessage(t *testing.T) {
	_, err := TimestampToUnix("not a date")
	if err == nil || err.Error() != "Invalid timestamp: not a date" {
		t.Errorf("error = %v", err)
	}
	_, err = TimestampToUnix("abcL")
	if err == nil || err.Error() != "invalid literal for int() with base 10: 'abc'" {
		t.Errorf("error = %v", err)
	}
}

func TestIntegersOutsideInt64AreErrors(t *testing.T) {
	for _, text := range []string{"9223372036854775808", "-9223372036854775809", "99999999999999999999999"} {
		if value, err := ParsePyInt(text); err == nil {
			t.Errorf("ParsePyInt(%q) = %d, want an error", text, value)
		}
	}
}

func BenchmarkRemoveColorCodes(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		RemoveColorCodes("§b[MVP§c+§b] SomePlayerName§f")
	}
}

func BenchmarkNumerize(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		Numerize(1_234_567_890)
	}
}
