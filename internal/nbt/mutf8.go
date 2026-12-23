package nbt

import (
	"errors"
	"unicode/utf8"
)

var (
	errNullByte  = errors.New("mutf-8: embedded NULL byte in input")
	errTruncated = errors.New("mutf-8: codepoint started, but input too short to finish")
)

// decodeMUTF8 decodes Java's modified UTF-8 the way the mutf8 C extension
// that Python's nbt package uses does:
//
//   - a 0x00 byte is an error
//   - two- and three-byte forms do not check their continuation bytes, so
//     overlong forms such as C0 80 decode (to U+0000)
//   - a CESU-8 surrogate pair (ED Ax xx ED Bx xx) joins into one code point
//     with the extension's formula, which ORs 0x10000 in rather than adding it
//   - any other lead byte from 0x80 up, such as F0, is read as the Latin-1
//     character with that value
//
// Python keeps a lone surrogate in the string. Go strings are UTF-8, so a
// lone surrogate becomes U+FFFD here.
func decodeMUTF8(data []byte) (string, error) {
	if plainUTF8(data) {
		return string(data), nil
	}
	out := make([]byte, 0, len(data)+8)
	n := len(data)
	for i := 0; i < n; {
		b1 := data[i]
		i++
		var r rune
		switch {
		case b1 == 0:
			return "", errNullByte
		case b1 < 0x80:
			out = append(out, b1)
			continue
		case b1&0xE0 == 0xC0:
			if i >= n {
				return "", errTruncated
			}
			r = rune(b1&0x1F)<<6 | rune(data[i]&0x3F)
			i++
		case b1&0xF0 == 0xE0:
			if i+1 >= n {
				return "", errTruncated
			}
			b2, b3 := data[i], data[i+1]
			if b1 == 0xED && b2&0xF0 == 0xA0 {
				if i+4 >= n {
					return "", errTruncated
				}
				b4, b5, b6 := data[i+2], data[i+3], data[i+4]
				if b4 == 0xED && b5&0xF0 == 0xB0 {
					r = 0x10000 | rune(b2&0x0F)<<16 | rune(b3&0x3F)<<10 | rune(b5&0x0F)<<6 | rune(b6&0x3F)
					out = utf8.AppendRune(out, r)
					i += 5
					continue
				}
			}
			r = rune(b1&0x0F)<<12 | rune(b2&0x3F)<<6 | rune(b3&0x3F)
			i += 2
		default:
			r = rune(b1)
		}
		out = utf8.AppendRune(out, r)
	}
	return string(out), nil
}

// plainUTF8 reports whether modified UTF-8 decoding would return the bytes
// unchanged: valid UTF-8 with no NUL byte and no four-byte sequence.
func plainUTF8(data []byte) bool {
	ascii := true
	for _, b := range data {
		if b == 0 || b >= 0xF0 {
			return false
		}
		if b >= 0x80 {
			ascii = false
		}
	}
	return ascii || utf8.Valid(data)
}
