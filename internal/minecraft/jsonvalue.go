package minecraft

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

type jsonKind uint8

const (
	jsonNull jsonKind = iota
	jsonBool
	jsonNumber
	jsonString
	jsonArray
	jsonObject
)

// jsonValue is a parsed JSON value that keeps the order of object keys.
//
// A MOTD chat component can be a string, an object, or a list, and mcstatus
// treats each type differently, so the status response is not decoded into
// fixed structs. Key order matters in one corner case that mcstatus allows,
// an "extra" field that holds an object.
type jsonValue struct {
	kind    jsonKind
	boolean bool
	// text is the string value, or the literal of a number.
	text  string
	items []jsonValue
	// keys lists the object's keys in the order they first appear. A repeated
	// key keeps its first place and takes its last value, as in Python.
	keys   []string
	fields map[string]jsonValue
}

// get returns the value under key. It reports false when the receiver is not
// an object or has no such key.
func (v jsonValue) get(key string) (jsonValue, bool) {
	value, ok := v.fields[key]
	return value, ok
}

// present returns the value under key when it exists and is not null, which
// is what Python's `item.get(key) is not None` tests.
func (v jsonValue) present(key string) (jsonValue, bool) {
	value, ok := v.fields[key]
	return value, ok && value.kind != jsonNull
}

// parseJSONValue parses exactly one JSON value from raw.
func parseJSONValue(raw []byte) (jsonValue, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := readJSONValue(decoder)
	if err != nil {
		return jsonValue{}, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return jsonValue{}, errors.New("unexpected data after the JSON value")
	}
	return value, nil
}

func readJSONValue(decoder *json.Decoder) (jsonValue, error) {
	token, err := decoder.Token()
	if err != nil {
		return jsonValue{}, err
	}
	switch typed := token.(type) {
	case nil:
		return jsonValue{kind: jsonNull}, nil
	case bool:
		return jsonValue{kind: jsonBool, boolean: typed}, nil
	case json.Number:
		return jsonValue{kind: jsonNumber, text: typed.String()}, nil
	case string:
		return jsonValue{kind: jsonString, text: typed}, nil
	case json.Delim:
		switch typed {
		case '[':
			value := jsonValue{kind: jsonArray}
			for decoder.More() {
				item, err := readJSONValue(decoder)
				if err != nil {
					return jsonValue{}, err
				}
				value.items = append(value.items, item)
			}
			_, err := decoder.Token()
			return value, err
		case '{':
			value := jsonValue{kind: jsonObject, fields: make(map[string]jsonValue)}
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return jsonValue{}, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return jsonValue{}, fmt.Errorf("unexpected object key %v", keyToken)
				}
				field, err := readJSONValue(decoder)
				if err != nil {
					return jsonValue{}, err
				}
				if _, repeated := value.fields[key]; !repeated {
					value.keys = append(value.keys, key)
				}
				value.fields[key] = field
			}
			_, err := decoder.Token()
			return value, err
		}
	}
	return jsonValue{}, fmt.Errorf("unexpected JSON token %v", token)
}
