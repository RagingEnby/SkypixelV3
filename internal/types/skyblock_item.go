package types

import (
	"bytes"
	"encoding/json"
)

// ItemError is a problem with catalog data. Message is the text of the
// Python ValueError, kept as is.
type ItemError struct{ Message string }

func (e *ItemError) Error() string { return e.Message }

// ErrItemID is returned for a catalog item without a text id.
var ErrItemID error = &ItemError{Message: "Each item needs a string id."}

// TextState says what a catalog field held in the API response.
type TextState uint8

const (
	// TextMissing means the item has no such field.
	TextMissing TextState = iota
	// TextSet means the field is JSON text. The text may be empty.
	TextSet
	// TextFalsy means the field is not text and is false in Python: null,
	// false, zero, or an empty list or object.
	TextFalsy
	// TextOther means the field is not text and is true in Python, such as a
	// nonzero number or a nonempty list.
	TextOther
)

// OptionalText is a catalog field that should be text. Python reads these
// fields from an open dict and treats a missing field, a text field, and a
// field of another type differently, so the state is kept.
type OptionalText struct {
	Text  string
	State TextState
}

// IsText reports whether the field is JSON text.
func (o OptionalText) IsText() bool { return o.State == TextSet }

// Truthy reports whether Python would treat the field as true.
func (o OptionalText) Truthy() bool {
	return o.State == TextOther || (o.State == TextSet && o.Text != "")
}

// SkyblockItem is one entry of the SkyBlock item catalog. Only the fields the
// bot reads are decoded. Raw keeps the whole entry so the items.json cache
// holds everything the API returned.
type SkyblockItem struct {
	ID          string
	Name        OptionalText
	Category    OptionalText
	Material    OptionalText
	Color       OptionalText
	Description OptionalText
	// Raw is the entry as the API returned it.
	Raw json.RawMessage
}

// UnmarshalJSON decodes one catalog entry. It fails with ErrItemID when the
// entry is not an object with a text id.
func (s *SkyblockItem) UnmarshalJSON(data []byte) error {
	// The entry is an open object. Its fields are picked out by name below.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return ErrItemID
	}
	id := optionalText(fields, "id")
	if !id.IsText() {
		return ErrItemID
	}
	*s = SkyblockItem{
		ID:          id.Text,
		Name:        optionalText(fields, "name"),
		Category:    optionalText(fields, "category"),
		Material:    optionalText(fields, "material"),
		Color:       optionalText(fields, "color"),
		Description: optionalText(fields, "description"),
		Raw:         bytes.Clone(data),
	}
	return nil
}

// MarshalJSON returns the entry as the API returned it. An item built in code
// is written with the fields it has.
func (s SkyblockItem) MarshalJSON() ([]byte, error) {
	if len(s.Raw) > 0 {
		return s.Raw, nil
	}
	fields := map[string]string{"id": s.ID}
	for name, value := range map[string]OptionalText{
		"name": s.Name, "category": s.Category, "material": s.Material,
		"color": s.Color, "description": s.Description,
	} {
		if value.IsText() {
			fields[name] = value.Text
		}
	}
	return json.Marshal(fields)
}

func optionalText(fields map[string]json.RawMessage, name string) OptionalText {
	raw, ok := fields[name]
	if !ok {
		return OptionalText{State: TextMissing}
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			return OptionalText{Text: text, State: TextSet}
		}
	}
	if jsonFalsy(raw) {
		return OptionalText{State: TextFalsy}
	}
	return OptionalText{State: TextOther}
}

// jsonFalsy reports whether Python treats the decoded JSON value as false.
func jsonFalsy(raw []byte) bool {
	switch string(raw) {
	case "null", "false", "[]", "{}":
		return true
	}
	if len(raw) == 0 {
		return true
	}
	switch raw[0] {
	case '[':
		var list []json.RawMessage
		return json.Unmarshal(raw, &list) == nil && len(list) == 0
	case '{':
		var object map[string]json.RawMessage
		return json.Unmarshal(raw, &object) == nil && len(object) == 0
	case 't', 'f', 'n':
		return false
	}
	var number float64
	return json.Unmarshal(raw, &number) == nil && number == 0
}
