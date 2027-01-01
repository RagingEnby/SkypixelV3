package ranktracker

import (
	"unicode/utf8"

	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// parsePlainLists reads a rank lists body in the plain form the API sends:
// an object that maps each rank to an array of {"id": ..., "name": ...}
// objects, every string free of escapes, and no rank named twice. It reads
// the body once, where encoding/json reads it twice and allocates for each
// field. It reports false for any other body, valid or not, and the caller
// decodes that body with encoding/json, which decides its result.
func parsePlainLists(body []byte) (*Lists, bool) {
	// A quote is ASCII, so every string between quotes in valid UTF-8 text
	// is valid UTF-8 too.
	if !utf8.Valid(body) {
		return nil, false
	}
	p := plainParser{data: body}
	if !p.consume('{') {
		return nil, false
	}
	lists := store.NewMap[[]Player](8)
	for {
		rank, ok := p.text()
		if !ok || lists.Has(string(rank)) || !p.consume(':') {
			return nil, false
		}
		players, ok := p.players()
		if !ok {
			return nil, false
		}
		lists.Set(string(rank), players)
		if p.consume(',') {
			continue
		}
		if !p.consume('}') {
			return nil, false
		}
		break
	}
	p.skipSpace()
	return lists, p.pos == len(p.data)
}

// plainParser reads the JSON grammar parsePlainLists accepts.
type plainParser struct {
	data []byte
	pos  int
}

func (p *plainParser) skipSpace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

// consume skips whitespace and reads b if it comes next.
func (p *plainParser) consume(b byte) bool {
	p.skipSpace()
	if p.pos < len(p.data) && p.data[p.pos] == b {
		p.pos++
		return true
	}
	return false
}

// text reads a string without escapes and returns its bytes, which point
// into the body.
func (p *plainParser) text() ([]byte, bool) {
	if !p.consume('"') {
		return nil, false
	}
	start := p.pos
	for ; p.pos < len(p.data); p.pos++ {
		switch c := p.data[p.pos]; {
		case c == '"':
			p.pos++
			return p.data[start : p.pos-1], true
		case c == '\\' || c < 0x20:
			return nil, false
		}
	}
	return nil, false
}

// players reads one rank's array of players.
func (p *plainParser) players() ([]Player, bool) {
	if !p.consume('[') {
		return nil, false
	}
	players := []Player{}
	if p.consume(']') {
		return players, true
	}
	for {
		player, ok := p.player()
		if !ok {
			return nil, false
		}
		players = append(players, player)
		if p.consume(',') {
			continue
		}
		return players, p.consume(']')
	}
}

// player reads an object with exactly an "id" and a "name" string.
func (p *plainParser) player() (Player, bool) {
	var player Player
	if !p.consume('{') {
		return player, false
	}
	hasID, hasName := false, false
	for {
		key, ok := p.text()
		if !ok || !p.consume(':') {
			return player, false
		}
		value, ok := p.text()
		if !ok {
			return player, false
		}
		switch {
		case string(key) == "id" && !hasID:
			player.ID, hasID = string(value), true
		case string(key) == "name" && !hasName:
			player.Name, hasName = string(value), true
		default:
			return player, false
		}
		if p.consume(',') {
			continue
		}
		return player, hasID && hasName && p.consume('}')
	}
}
