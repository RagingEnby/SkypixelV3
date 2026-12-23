// Package nbt decodes the base64, gzip-compressed NBT item data that the
// Hypixel API sends. It ports skypixel/domain/nbt.py and the part of the
// Python nbt package that file uses, with the same results and errors.
package nbt

import (
	"bytes"
	"encoding/base64"
	"strings"
	"sync"
	"unsafe"
)

// buffers holds the scratch space for one decode: the base64 output and the
// decompressed NBT. Decoded strings are copies, so the buffers are reused.
type buffers struct {
	raw      []byte
	inflated bytes.Buffer
}

var bufferPool = sync.Pool{New: func() any { return new(buffers) }}

// maxPooledBuffer keeps one huge payload from pinning memory in the pool.
const maxPooledBuffer int = 1 << 20

// Decode decodes base64 item data into its items. Empty item compounds are
// left out, as in Python. Every error is an *ItemDecodeError.
func Decode(itemBytes string) ([]Compound, error) {
	// Python's b64decode(validate=True) rejects any character outside the
	// alphabet. Go's decoder skips line breaks, so reject them first.
	if strings.ContainsAny(itemBytes, "\r\n") {
		return nil, ErrBase64
	}
	buf := bufferPool.Get().(*buffers)
	defer func() {
		if cap(buf.raw) <= maxPooledBuffer && buf.inflated.Cap() <= maxPooledBuffer {
			buf.inflated.Reset()
			bufferPool.Put(buf)
		}
	}()
	size := base64.StdEncoding.DecodedLen(len(itemBytes))
	if cap(buf.raw) < size {
		buf.raw = make([]byte, size)
	}
	// The decoder only reads src, so it can view the string's bytes directly
	// instead of copying a payload that can be tens of kilobytes.
	src := unsafe.Slice(unsafe.StringData(itemBytes), len(itemBytes))
	n, err := base64.StdEncoding.Decode(buf.raw[:size], src)
	if err != nil {
		return nil, wrap(ErrBase64, err)
	}
	if err := gunzip(buf.raw[:n], &buf.inflated); err != nil {
		return nil, wrap(ErrMalformed, err)
	}
	root, err := parseRoot(buf.inflated.Bytes())
	if err != nil {
		return nil, wrap(ErrMalformed, err)
	}
	items, ok := itemList(root)
	if !ok {
		return nil, ErrNotItemList
	}
	kept := items[:0]
	for _, item := range items {
		if len(item) == 0 {
			continue
		}
		if _, err := ensure(item, 0); err != nil {
			return nil, err
		}
		kept = append(kept, item)
	}
	return kept, nil
}

// DecodeSingle returns the first item of the item data.
func DecodeSingle(itemBytes string) (Compound, error) {
	items, err := Decode(itemBytes)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNoItems
	}
	return items[0], nil
}

// DecodeAny is Decode for a value of unknown type, such as a field of an
// API response decoded as JSON. Anything other than a string returns
// ErrNotText.
func DecodeAny(itemBytes any) ([]Compound, error) {
	text, ok := itemBytes.(string)
	if !ok {
		return nil, ErrNotText
	}
	return Decode(text)
}

// DecodeSingleAny is DecodeSingle for a value of unknown type. Anything
// other than a string returns ErrNotText.
func DecodeSingleAny(itemBytes any) (Compound, error) {
	text, ok := itemBytes.(string)
	if !ok {
		return nil, ErrNotText
	}
	return DecodeSingle(text)
}

// itemList returns the root's "i" list when the root holds only that key and
// the list holds only compounds. An empty int or long array also counts as
// an empty list, because Python sees both as an empty list.
func itemList(root Compound) ([]Compound, bool) {
	if len(root) != 1 || root[0].Key != "i" {
		return nil, false
	}
	switch list := root[0].Value.(type) {
	case List:
		items := make([]Compound, len(list))
		for i, entry := range list {
			item, ok := entry.(Compound)
			if !ok {
				return nil, false
			}
			items[i] = item
		}
		return items, true
	case []int:
		return []Compound{}, len(list) == 0
	}
	return nil, false
}
