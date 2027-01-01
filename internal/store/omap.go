package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
)

// Map is a string-keyed map that keeps insertion order, like a Python dict.
// Tracker state and JSON objects keep their key order through a load and a
// save, so a listing built from state comes out in the same order as in the
// Python bot. Setting an existing key keeps its position. The zero value is
// an empty map ready to use. A Map is not safe for concurrent writes.
type Map[V any] struct {
	keys   []string
	values map[string]V
}

// NewMap returns an empty map with room for size keys.
func NewMap[V any](size int) *Map[V] {
	return &Map[V]{keys: make([]string, 0, size), values: make(map[string]V, size)}
}

// Len returns the number of keys.
func (m *Map[V]) Len() int {
	if m == nil {
		return 0
	}
	return len(m.keys)
}

// Get returns the value for key and whether it is present.
func (m *Map[V]) Get(key string) (V, bool) {
	if m == nil {
		var zero V
		return zero, false
	}
	value, ok := m.values[key]
	return value, ok
}

// Has reports whether key is present.
func (m *Map[V]) Has(key string) bool {
	_, ok := m.Get(key)
	return ok
}

// Set stores value. A new key goes to the end.
func (m *Map[V]) Set(key string, value V) {
	if m.values == nil {
		m.values = make(map[string]V)
	}
	if _, ok := m.values[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.values[key] = value
}

// Delete removes key and reports whether it was present.
func (m *Map[V]) Delete(key string) bool {
	if m == nil {
		return false
	}
	if _, ok := m.values[key]; !ok {
		return false
	}
	delete(m.values, key)
	m.keys = slices.DeleteFunc(m.keys, func(k string) bool { return k == key })
	return true
}

// Keys returns the keys in order. The caller may change the slice.
func (m *Map[V]) Keys() []string {
	if m == nil {
		return nil
	}
	return slices.Clone(m.keys)
}

// All yields each key and value in order.
func (m *Map[V]) All() iter.Seq2[string, V] {
	return func(yield func(string, V) bool) {
		if m == nil {
			return
		}
		for _, key := range m.keys {
			if !yield(key, m.values[key]) {
				return
			}
		}
	}
}

// Clone returns a shallow copy.
func (m *Map[V]) Clone() *Map[V] {
	if m == nil {
		return NewMap[V](0)
	}
	clone := NewMap[V](len(m.keys))
	clone.keys = append(clone.keys, m.keys...)
	for key, value := range m.values {
		clone.values[key] = value
	}
	return clone
}

// MarshalJSON writes the object with its keys in order.
func (m *Map[V]) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	if err := m.writeObject(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeCompact writes the object for EncodePythonJSON. A nil map writes
// nothing and reports false, because encoding/json writes it as null.
func (m *Map[V]) writeCompact(buf *bytes.Buffer) (bool, error) {
	if m == nil {
		return false, nil
	}
	return true, m.writeObject(buf)
}

// writeObject writes the object as compact JSON with its keys in order.
// Every value goes through encoding/json, which compacts the output of
// MarshalJSON methods, so the text is already what encoding/json would
// write for the whole map.
func (m *Map[V]) writeObject(buf *bytes.Buffer) error {
	buf.WriteByte('{')
	if m != nil {
		encoder := json.NewEncoder(buf)
		encoder.SetEscapeHTML(false)
		for i, key := range m.keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeKey(buf, encoder, key); err != nil {
				return err
			}
			buf.WriteByte(':')
			var value any = m.values[key]
			if raw, ok := value.(json.RawMessage); ok {
				// encoding/json rejects a raw NaN or Infinity, so they go
				// through as markers. EncodePythonJSON turns them back.
				if marked, found := markNonFinite(raw); found {
					value = json.RawMessage(marked)
				}
			}
			if err := encoder.Encode(value); err != nil {
				return fmt.Errorf("encode %q: %w", key, err)
			}
			trimNewline(buf)
		}
	}
	buf.WriteByte('}')
	return nil
}

// writeKey writes an object key as a JSON string. A key of printable ASCII
// without a quote or backslash, such as a UUID, is written as it is, which
// is what encoding/json writes for it. Any other key goes through
// encoding/json.
func writeKey(buf *bytes.Buffer, encoder *json.Encoder, key string) error {
	for i := 0; i < len(key); i++ {
		if b := key[i]; b < 0x20 || b > 0x7e || b == '"' || b == '\\' {
			if err := encoder.Encode(key); err != nil {
				return err
			}
			trimNewline(buf)
			return nil
		}
	}
	buf.WriteByte('"')
	buf.WriteString(key)
	buf.WriteByte('"')
	return nil
}

// UnmarshalJSON reads a JSON object and keeps its key order. A repeated key
// keeps its first position and its last value, as json.loads does. Bare
// NaN, Infinity and -Infinity are accepted, as json.loads accepts them: a
// json.RawMessage value keeps them as written. Other value types cannot
// hold them and fail to decode.
func (m *Map[V]) UnmarshalJSON(data []byte) error {
	data, marked := markNonFinite(data)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return errNotObject
	}
	m.keys = m.keys[:0]
	m.values = make(map[string]V)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return fmt.Errorf("unexpected object key %v", token)
		}
		var value V
		if err := decoder.Decode(&value); err != nil {
			return fmt.Errorf("decode %q: %w", key, err)
		}
		if marked {
			if raw, ok := any(&value).(*json.RawMessage); ok {
				*raw = unmarkNonFinite(*raw)
			}
		}
		m.Set(key, value)
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	// State loads call this method directly, bypassing json.Unmarshal's
	// check that the document contains exactly one value.
	if _, err := decoder.Token(); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("unexpected data after JSON object")
	}
	return nil
}

var errNotObject = errors.New("expected a JSON object")

func trimNewline(buf *bytes.Buffer) {
	if n := buf.Len(); n > 0 && buf.Bytes()[n-1] == '\n' {
		buf.Truncate(n - 1)
	}
}
