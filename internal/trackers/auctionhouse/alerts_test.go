package auctionhouse

import (
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
)

func TestFormatSeymourMatches(t *testing.T) {
	matches := []colors.Match{
		{Name: "Bleached", RGB: [3]int{160, 101, 64}, Distance: 1.234},
		{Name: "Pure White", RGB: [3]int{255, 255, 255}},
		{Name: "Pure Black"},
		{Name: "Great Spook #1B001F", RGB: [3]int{27, 0, 31}},
	}
	want := "```ansi\n" +
		"\x1b[38;2;160;101;64mBleached\x1b[0m: 1.23\n" +
		"\x1b[38;2;255;255;255mPure White\x1b[0m: 0.0\n" +
		"\x1b[48;2;240;240;240m\x1b[38;2;0;0;0mPure Black\x1b[0m: 0.0\n" +
		"\x1b[48;2;240;240;240m\x1b[38;2;27;0;31mGreat Spook #1B001F\x1b[0m: 0.0```"
	if got := formatSeymourMatches(matches); got != want {
		t.Errorf("formatSeymourMatches = %q, want %q", got, want)
	}
}
