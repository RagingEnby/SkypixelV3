package nbt

import (
	"bytes"
	"encoding/json"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// A decoded value has one of these dynamic types, matching what Python's
// decode returns:
//
//   - int: TAG_Byte, TAG_Short, TAG_Int, TAG_Long, and JSON integers
//   - float64: TAG_Float (widened), TAG_Double, and JSON numbers with a
//     fraction or exponent
//   - string: TAG_String, TAG_Byte_Array as base64 text, JSON strings
//   - bool and nil: JSON true, false, and null from petInfo
//   - Compound: TAG_Compound and JSON objects
//   - List: TAG_List and JSON arrays
//   - []int: TAG_Int_Array and TAG_Long_Array
//
// Containers are never nil, so an empty one is stored in MongoDB as an empty
// document or array, as PyMongo stores an empty dict or list.

// Compound is an NBT compound or a JSON object, with keys in the order they
// were read. A repeated key keeps its first position and its last value, as
// a Python dict does. The underlying type is the same as bson.D, so the
// MongoDB driver stores it as an embedded document with the same key order
// PyMongo uses for the Python dict. Go ints are stored as int32 when they
// fit and int64 otherwise, which is also what PyMongo does.
type Compound []bson.E

// List is an NBT list or a JSON array.
type List []any

// Get returns the value at key.
func (c Compound) Get(key string) (any, bool) {
	for i := range c {
		if c[i].Key == key {
			return c[i].Value, true
		}
	}
	return nil, false
}

// Child returns the compound at key. ok is false when the key is missing or
// holds another type.
func (c Compound) Child(key string) (child Compound, ok bool) {
	value, found := c.Get(key)
	if !found {
		return nil, false
	}
	child, ok = value.(Compound)
	return child, ok
}

// Int returns the integer at key. ok is false when the key is missing or
// holds another type.
func (c Compound) Int(key string) (number int, ok bool) {
	value, found := c.Get(key)
	if !found {
		return 0, false
	}
	number, ok = value.(int)
	return number, ok
}

// String returns the text at key. ok is false when the key is missing or
// holds another type.
func (c Compound) String(key string) (text string, ok bool) {
	value, found := c.Get(key)
	if !found {
		return "", false
	}
	text, ok = value.(string)
	return text, ok
}

// Truthy reports whether Python would treat the decoded value as true: a
// nonzero number, nonempty text or container, or true.
func Truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case int:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v != ""
	case Compound:
		return len(v) > 0
	case List:
		return len(v) > 0
	case []int:
		return len(v) > 0
	}
	return true
}

// MarshalJSON writes the compound as a JSON object with its keys in order.
// NaN and infinite floats cannot be written and return an error.
func (c Compound) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, field := range c {
		if i > 0 {
			out.WriteByte(',')
		}
		key, err := json.Marshal(field.Key)
		if err != nil {
			return nil, err
		}
		out.Write(key)
		out.WriteByte(':')
		value, err := json.Marshal(field.Value)
		if err != nil {
			return nil, err
		}
		out.Write(value)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// MarshalJSON writes the list as a JSON array. An empty list is [] rather
// than null.
func (l List) MarshalJSON() ([]byte, error) {
	if l == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]any(l))
}

// builder adds fields to a compound with Python dict semantics. Small
// compounds look up repeated keys with a scan; large ones build an index.
type builder struct {
	fields Compound
	index  map[string]int
}

const indexThreshold int = 16

func (b *builder) set(key string, value any) {
	if b.index != nil {
		if at, ok := b.index[key]; ok {
			b.fields[at].Value = value
			return
		}
		b.index[key] = len(b.fields)
		b.fields = append(b.fields, bson.E{Key: key, Value: value})
		return
	}
	for i := range b.fields {
		if b.fields[i].Key == key {
			b.fields[i].Value = value
			return
		}
	}
	b.fields = append(b.fields, bson.E{Key: key, Value: value})
	if len(b.fields) >= indexThreshold {
		b.index = make(map[string]int, len(b.fields)*2)
		for i := range b.fields {
			b.index[b.fields[i].Key] = i
		}
	}
}

func (b *builder) compound() Compound {
	if b.fields == nil {
		return Compound{}
	}
	return b.fields
}
