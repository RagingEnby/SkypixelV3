package store

import (
	"bytes"
	"unicode/utf8"
)

// Python's json module reads and writes NaN, Infinity and -Infinity as bare
// tokens. encoding/json rejects them, so the store swaps each one for a
// marker string before encoding/json sees it and swaps it back afterwards.
// The marker starts with a NUL character, which no real state value holds.
const markerPrefix string = `"\u0000skypixel:`

var nonFiniteTokens = [...]string{"NaN", "Infinity", "-Infinity"}

// markNonFinite replaces each bare NaN, Infinity and -Infinity token in
// JSON text with its marker string. It reports whether it found any. Text
// without them comes back unchanged and is not copied.
func markNonFinite(data []byte) ([]byte, bool) {
	if !bytes.Contains(data, []byte("NaN")) && !bytes.Contains(data, []byte("Infinity")) {
		return data, false
	}
	var out []byte
	last := 0
	inString := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if inString {
			switch b {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		if b == '"' {
			inString = true
			continue
		}
		if b != 'N' && b != 'I' && b != '-' {
			continue
		}
		for _, token := range nonFiniteTokens {
			if bytes.HasPrefix(data[i:], []byte(token)) {
				out = append(out, data[last:i]...)
				out = append(out, markerPrefix...)
				out = append(out, token...)
				out = append(out, '"')
				i += len(token) - 1
				last = i + 1
				break
			}
		}
	}
	if out == nil {
		return data, false
	}
	return append(out, data[last:]...), true
}

// markerAt returns the bare token for a marker string at the start of data,
// and the marker's length, or 0 when data does not start with a marker.
func markerAt(data []byte) (string, int) {
	if !bytes.HasPrefix(data, []byte(markerPrefix)) {
		return "", 0
	}
	rest := data[len(markerPrefix):]
	for _, token := range nonFiniteTokens {
		if len(rest) > len(token) && bytes.HasPrefix(rest, []byte(token)) && rest[len(token)] == '"' {
			return token, len(markerPrefix) + len(token) + 1
		}
	}
	return "", 0
}

// unmarkNonFinite turns marker strings back into bare tokens and leaves the
// rest of the text as it is.
func unmarkNonFinite(data []byte) []byte {
	if !bytes.Contains(data, []byte(markerPrefix)) {
		return data
	}
	out := make([]byte, 0, len(data))
	inString := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if inString {
			out = append(out, b)
			switch b {
			case '\\':
				if i+1 < len(data) {
					i++
					out = append(out, data[i])
				}
			case '"':
				inString = false
			}
			continue
		}
		if b == '"' {
			if token, n := markerAt(data[i:]); n > 0 {
				out = append(out, token...)
				i += n - 1
				continue
			}
			inString = true
		}
		out = append(out, b)
	}
	return out
}

// pythonText rewrites JSON text from encoding/json into the bytes Python's
// json.dumps writes for the same value with ensure_ascii on. Inside strings
// every character outside printable ASCII becomes a lowercase \u escape,
// &, < and > stay as they are (json.Marshal and saved raw values escape
// them), \/ becomes /, and \b, \f, \n, \r and \t keep their short forms.
// Non-finite markers become bare NaN, Infinity and -Infinity. Text that
// needs none of this comes back unchanged and is not copied.
func pythonText(data []byte) []byte {
	if !needsPythonText(data) {
		return data
	}
	out := make([]byte, 0, len(data)+len(data)/8)
	for i := 0; i < len(data); {
		b := data[i]
		if b != '"' {
			out = append(out, b)
			i++
			continue
		}
		if token, n := markerAt(data[i:]); n > 0 {
			out = append(out, token...)
			i += n
			continue
		}
		out = append(out, '"')
		i++
	str:
		for i < len(data) {
			b := data[i]
			switch {
			case b == '"':
				out = append(out, '"')
				i++
				break str
			case b == '\\':
				unit, n := decodeEscape(data[i:])
				if n == 0 {
					// Not valid JSON; copy the backslash as it is.
					out = append(out, b)
					i++
					continue
				}
				out = appendPythonUnit(out, unit)
				i += n
			case b < utf8.RuneSelf:
				out = appendPythonUnit(out, rune(b))
				i++
			default:
				r, size := utf8.DecodeRune(data[i:])
				i += size
				if r > 0xFFFF {
					r -= 0x10000
					out = appendUnicodeEscape(out, 0xD800+(r>>10))
					out = appendUnicodeEscape(out, 0xDC00+(r&0x3FF))
					continue
				}
				out = appendUnicodeEscape(out, r)
			}
		}
	}
	return out
}

// needsPythonText reports whether pythonText would change data: it has a
// byte outside printable ASCII, a \u escape, or an escaped slash.
func needsPythonText(data []byte) bool {
	for i, b := range data {
		if b >= 0x7f {
			return true
		}
		if b == '\\' && i+1 < len(data) && (data[i+1] == 'u' || data[i+1] == '/') {
			return true
		}
	}
	return false
}

// decodeEscape reads the escape at the start of data and returns the UTF-16
// code unit it stands for and its length, or 0 when it is not valid.
func decodeEscape(data []byte) (rune, int) {
	if len(data) < 2 {
		return 0, 0
	}
	switch data[1] {
	case '"', '\\', '/':
		return rune(data[1]), 2
	case 'b':
		return '\b', 2
	case 'f':
		return '\f', 2
	case 'n':
		return '\n', 2
	case 'r':
		return '\r', 2
	case 't':
		return '\t', 2
	case 'u':
		if len(data) < 6 {
			return 0, 0
		}
		var unit rune
		for _, c := range data[2:6] {
			switch {
			case c >= '0' && c <= '9':
				unit = unit<<4 | rune(c-'0')
			case c >= 'a' && c <= 'f':
				unit = unit<<4 | rune(c-'a'+10)
			case c >= 'A' && c <= 'F':
				unit = unit<<4 | rune(c-'A'+10)
			default:
				return 0, 0
			}
		}
		return unit, 6
	}
	return 0, 0
}

// appendPythonUnit writes one UTF-16 code unit of a string the way Python's
// ensure_ascii encoder does.
func appendPythonUnit(out []byte, unit rune) []byte {
	switch unit {
	case '"':
		return append(out, '\\', '"')
	case '\\':
		return append(out, '\\', '\\')
	case '\b':
		return append(out, '\\', 'b')
	case '\f':
		return append(out, '\\', 'f')
	case '\n':
		return append(out, '\\', 'n')
	case '\r':
		return append(out, '\\', 'r')
	case '\t':
		return append(out, '\\', 't')
	}
	if unit >= 0x20 && unit <= 0x7e {
		return append(out, byte(unit))
	}
	return appendUnicodeEscape(out, unit)
}
