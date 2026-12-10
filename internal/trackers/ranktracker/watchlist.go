package ranktracker

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
)

// WatchListLimit is the most players the watchlist holds.
const WatchListLimit int = 25

// WatchEntry is one player in the rank watchlist.
//
// The watchlist saves each entry as a JSON object with the keys rankname,
// name, and added_by. Entries saved before the watchlist recorded who added a
// player are the rank name itself, a JSON string; Legacy marks those.
type WatchEntry struct {
	// Legacy marks an entry saved as the bare rank name. RankName holds it.
	Legacy bool
	// RankName is the rank name seen at the last scan. It is nil until the
	// first scan after the player was added.
	RankName *string
	// Name is the player's name when they were added, or nil when the saved
	// entry has no name.
	Name *string
	// AddedBy is the Discord user who added the player, or nil when the saved
	// entry does not say.
	AddedBy *int64
}

// NewWatchEntry returns the entry that /ranks watch saves.
func NewWatchEntry(name string, addedBy int64) WatchEntry {
	return WatchEntry{Name: &name, AddedBy: &addedBy}
}

// WithRankName returns a copy of the entry with a new rank name, like
// Python's {**entry, "rankname": rankname}.
func (e WatchEntry) WithRankName(rankname string) WatchEntry {
	e.RankName = &rankname
	return e
}

// NameOr returns the saved name, or fallback when there is none, like
// Python's entry.get("name", fallback).
func (e WatchEntry) NameOr(fallback string) string {
	if e.Name == nil {
		return fallback
	}
	return *e.Name
}

// AddedByText returns the adder's user id as text, or "None" when the entry
// does not say, as Python printed entry.get("added_by").
func (e WatchEntry) AddedByText() string {
	if e.AddedBy == nil {
		return "None"
	}
	return strconv.FormatInt(*e.AddedBy, 10)
}

// AddedByUser reports whether the user added the player. A legacy entry or
// one without added_by was added by nobody.
func (e WatchEntry) AddedByUser(userID int64) bool {
	return !e.Legacy && e.AddedBy != nil && *e.AddedBy == userID
}

// rankText returns the rank name for a log line, or "None".
func (e WatchEntry) rankText() string {
	if e.RankName == nil {
		return "None"
	}
	return *e.RankName
}

var errWatchEntry = errors.New("a watchlist entry must be a rank name or an object")

// watchObject is the saved object form. Pointers tell a missing key from a
// null or empty one.
type watchObject struct {
	RankName *string `json:"rankname"`
	Name     *string `json:"name,omitempty"`
	AddedBy  *int64  `json:"added_by,omitempty"`
}

// MarshalJSON writes a legacy entry as its rank name and any other entry as
// an object with rankname first, in the order the Python bot wrote the keys.
// Like Python's json.dumps, it does not escape <, >, and &.
func (e WatchEntry) MarshalJSON() ([]byte, error) {
	if e.Legacy {
		rankname := ""
		if e.RankName != nil {
			rankname = *e.RankName
		}
		return marshal(rankname)
	}
	return marshal(watchObject{RankName: e.RankName, Name: e.Name, AddedBy: e.AddedBy})
}

func marshal(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// UnmarshalJSON reads either saved form.
func (e *WatchEntry) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return errWatchEntry
	}
	switch data[0] {
	case '"':
		var rankname string
		if err := json.Unmarshal(data, &rankname); err != nil {
			return err
		}
		*e = WatchEntry{Legacy: true, RankName: &rankname}
		return nil
	case '{':
		var object watchObject
		if err := json.Unmarshal(data, &object); err != nil {
			return err
		}
		*e = WatchEntry{RankName: object.RankName, Name: object.Name, AddedBy: object.AddedBy}
		return nil
	}
	return errWatchEntry
}
