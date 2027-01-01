// Package format formats numbers, timestamps, and Minecraft text for
// Discord. It ports skypixel/formatting.py. The output matches the Python
// functions byte for byte.
package format

import (
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
)

// Obfuscated stands in for each letter of obfuscated (§k) text.
const Obfuscated string = "▒"

// pySpaceClass is the inside of a regexp character class that matches what
// Python's \s matches in a str pattern.
const pySpaceClass string = `\t-\r\x1c-\x20\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

// markdownPattern is the pattern disnake.utils.escape_markdown uses with its
// default arguments. Group 1 is a URL, which is left alone. Group 2 is
// markdown, which gets a backslash.
var markdownPattern = regexp.MustCompile(
	`(?m)(?:(<[^: >]+:/[^ >]+>|(?:https?|steam)://[^` + pySpaceClass + `<]+[^<.,:;"'\]` + pySpaceClass + `])` +
		`|([_\\~|*` + "`" + `]|^>(?:>>)?[` + pySpaceClass + `]|\[.+\]\(.+\)))`,
)

// codeLength is the byte length of a Minecraft format code: § is C2 A7 in
// UTF-8, and one more character follows it.
const codeLength int = 3

// isCode reports whether c can follow § in a format code.
func isCode(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' ||
		c == 'k' || c == 'l' || c == 'm' || c == 'n' || c == 'o' || c == 'r'
}

// firstCode returns the index of the first format code at or after start, or
// -1 when there is none. Game text only uses §, so "Q&A" holds no code.
func firstCode(text string, start int) int {
	for index := start; index+codeLength <= len(text); index++ {
		if text[index] == 0xc2 && text[index+1] == 0xa7 && isCode(text[index+2]) {
			return index
		}
	}
	return -1
}

// rankCodePattern also matches &, which the rank API writes its codes with.
var rankCodePattern = regexp.MustCompile(`[§&][0-9a-fA-Fklmnor]`)

// CleanRankname deletes the color codes from a rank API name.
func CleanRankname(rankname string) string {
	return rankCodePattern.ReplaceAllString(rankname, "")
}

// RemoveColorCodes deletes every Minecraft format code from text.
func RemoveColorCodes(text string) string {
	index := firstCode(text, 0)
	if index < 0 {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	position := 0
	for index >= 0 {
		out.WriteString(text[position:index])
		position = index + codeLength
		index = firstCode(text, position)
	}
	out.WriteString(text[position:])
	return out.String()
}

// ToANSI turns Minecraft color codes into the escapes of a Discord ansi code
// block. Colors use 24-bit escapes with Minecraft's exact RGB values.
// Obfuscated text shows as a block character in place of each letter.
func ToANSI(text string) string {
	index := firstCode(text, 0)
	if index < 0 {
		return text
	}
	var out strings.Builder
	out.Grow(len(text) + 32)
	obfuscated := false
	position := 0
	for index >= 0 {
		writeObfuscated(&out, text[position:index], obfuscated)
		position = index + codeLength
		code := text[position-1]
		if code >= 'A' && code <= 'F' {
			code += 'a' - 'A'
		}
		if rgb, ok := constants.ColorCode(code); ok {
			// A Minecraft color code also clears every format.
			obfuscated = false
			out.WriteString("\x1b[0;38;2;")
			out.WriteString(strconv.Itoa(rgb >> 16 & 0xff))
			out.WriteByte(';')
			out.WriteString(strconv.Itoa(rgb >> 8 & 0xff))
			out.WriteByte(';')
			out.WriteString(strconv.Itoa(rgb & 0xff))
			out.WriteByte('m')
		} else if code == 'k' {
			obfuscated = true
		} else {
			obfuscated = obfuscated && code != 'r'
			out.WriteString("\x1b[")
			out.WriteByte(ansiFormat(code))
			out.WriteByte('m')
		}
		index = firstCode(text, position)
	}
	writeObfuscated(&out, text[position:], obfuscated)
	out.WriteString("\x1b[0m")
	return out.String()
}

// ansiFormat returns the ansi digit of a Minecraft format code: bold,
// strikethrough, underline, italic, or reset.
func ansiFormat(code byte) byte {
	switch code {
	case 'l':
		return '1'
	case 'm':
		return '9'
	case 'n':
		return '4'
	case 'o':
		return '3'
	}
	return '0'
}

func writeObfuscated(out *strings.Builder, text string, obfuscated bool) {
	if !obfuscated {
		out.WriteString(text)
		return
	}
	for _, r := range text {
		if IsPySpace(r) {
			out.WriteRune(r)
		} else {
			out.WriteString(Obfuscated)
		}
	}
}

// ANSIBlock returns a code block that shows the lines with their Minecraft
// colors.
func ANSIBlock(lines []string) string {
	var out strings.Builder
	out.WriteString("```ansi\n")
	for index, line := range lines {
		if index > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(ToANSI(line))
	}
	out.WriteString("```")
	return out.String()
}

// EscapeMarkdown puts a backslash in front of Discord markdown, as
// disnake.utils.escape_markdown does. Links are left alone.
func EscapeMarkdown(text string) string {
	matches := markdownPattern.FindAllStringSubmatchIndex(text, -1)
	if matches == nil {
		return text
	}
	var out strings.Builder
	out.Grow(len(text) + len(matches))
	position := 0
	for _, match := range matches {
		out.WriteString(text[position:match[0]])
		// match[2] is the start of the URL group. An empty URL cannot match,
		// so a URL match always has a start past -1.
		if match[2] < 0 {
			out.WriteByte('\\')
		}
		out.WriteString(text[match[0]:match[1]])
		position = match[1]
	}
	out.WriteString(text[position:])
	return out.String()
}

var suffixes = [...]string{"", "K", "M", "B", "T"}

// Numerize shortens a whole number to at most two decimals and a K, M, B, or
// T suffix: 1234567 becomes 1.23M.
func Numerize(number int64) string {
	if number > -1000 && number < 1000 {
		return strconv.FormatInt(number, 10)
	}
	return shorten(divideByThousand(number))
}

// NumerizeFloat is Numerize for a number that Python held as a float. Small
// values print as Python prints a float, so 5.0 stays 5.0. Python raises an
// error for NaN and infinity. This returns their Python text.
func NumerizeFloat(number float64) string {
	if math.Abs(number) < 1000 || math.IsNaN(number) || math.IsInf(number, 0) {
		return PyFloat(number)
	}
	// Python rounds to a whole number first, ties to even.
	return shorten(math.RoundToEven(number) / 1000)
}

// divideByThousand returns number/1000 rounded once, as Python's division of
// two ints does. Converting a large int64 to float64 first would round twice.
func divideByThousand(number int64) float64 {
	const exact int64 = 1 << 53
	if number > -exact && number < exact {
		return float64(number) / 1000
	}
	quotient, _ := new(big.Rat).SetFrac64(number, 1000).Float64()
	return quotient
}

// shorten finishes Numerize. value is the number after its first division by
// a thousand.
func shorten(value float64) string {
	magnitude := 1
	for math.Abs(value) >= 1000 && magnitude < len(suffixes)-1 {
		value /= 1000
		magnitude++
	}
	// 999,999 becomes 999.999, which prints as 1000.00. Move it to the next suffix.
	if math.Abs(PyRound(value, 2)) >= 1000 && magnitude < len(suffixes)-1 {
		value /= 1000
		magnitude++
	}
	text := strconv.FormatFloat(value, 'f', 2, 64)
	text = strings.TrimRight(text, "0")
	text = strings.TrimRight(text, ".")
	return text + suffixes[magnitude]
}

// Commaize prints a whole number with thousands separators.
func Commaize(number int64) string {
	text := strconv.FormatInt(number, 10)
	if number < 0 {
		return "-" + groupDigits(text[1:])
	}
	return groupDigits(text)
}

// CommaizeFloat prints a number that Python held as a float with thousands
// separators in its whole part, as Python's "{:,}" format does.
func CommaizeFloat(number float64) string {
	text := PyFloat(number)
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	end := strings.IndexAny(text, ".e")
	if end < 0 {
		// inf and nan have no digits to group.
		return sign + text
	}
	return sign + groupDigits(text[:end]) + text[end:]
}

func groupDigits(digits string) string {
	if len(digits) <= 3 {
		return digits
	}
	var out strings.Builder
	out.Grow(len(digits) + len(digits)/3)
	head := len(digits) % 3
	if head == 0 {
		head = 3
	}
	out.WriteString(digits[:head])
	for index := head; index < len(digits); index += 3 {
		out.WriteByte(',')
		out.WriteString(digits[index : index+3])
	}
	return out.String()
}
