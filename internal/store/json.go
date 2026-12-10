package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"
)

// Error is a storage file that the bot cannot use, like Python's
// StorageError. Its message tells the operator what to fix.
type Error struct {
	Message string
	Err     error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) Unwrap() error { return e.Err }

// ReadJSON reads a JSON object from path, keeping its key order. A missing
// file reads as an empty object. A file that is not JSON, or holds something
// other than an object, is an *Error.
func ReadJSON(path string) (*Map[json.RawMessage], error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return NewMap[json.RawMessage](0), nil
	}
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, &Error{
			Message: fmt.Sprintf("Cannot read JSON from %s. Repair the file before starting the bot.", path),
			Err:     errInvalidJSON,
		}
	}
	result := NewMap[json.RawMessage](0)
	if err := result.UnmarshalJSON(data); err != nil {
		return nil, &Error{Message: fmt.Sprintf("Expected a JSON object in %s.", path), Err: err}
	}
	return result, nil
}

// WriteJSON replaces path with data encoded as indented JSON. It writes a
// temporary file in the same folder, syncs it, keeps the old file's mode,
// and renames it over path, so a crash leaves either the old file or the
// new one. The write is never interrupted once it starts, so ctx is only
// part of the signature for consistency.
func WriteJSON(_ context.Context, path string, data any, indent int) error {
	content, err := EncodePythonJSON(data, indent)
	if err != nil {
		return err
	}
	return writeAtomic(path, content, os.Rename)
}

var errInvalidJSON = errors.New("the file is not valid UTF-8 JSON")

// EncodePythonJSON encodes data close to Python's json.dumps(data,
// indent=indent): non-ASCII text as \u escapes, no HTML escaping, and no
// trailing newline. With indent 0 the output is compact, without the spaces
// Python puts after separators. Readers parse both forms the same way.
func EncodePythonJSON(data any, indent int) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if indent > 0 {
		encoder.SetIndent("", string(bytes.Repeat([]byte{' '}, indent)))
	}
	if err := encoder.Encode(data); err != nil {
		return nil, fmt.Errorf("encode JSON: %w", err)
	}
	trimNewline(&buf)
	return asciiJSON(buf.Bytes()), nil
}

// asciiJSON escapes non-ASCII characters as Python's ensure_ascii does. JSON
// text has non-ASCII bytes only inside strings, so a byte scan is enough.
func asciiJSON(data []byte) []byte {
	ascii := true
	for _, b := range data {
		if b >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return data
	}
	out := make([]byte, 0, len(data)+len(data)/4)
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		data = data[size:]
		if r < utf8.RuneSelf {
			out = append(out, byte(r))
			continue
		}
		if r > 0xFFFF {
			r -= 0x10000
			out = appendUnicodeEscape(out, 0xD800+(r>>10))
			out = appendUnicodeEscape(out, 0xDC00+(r&0x3FF))
			continue
		}
		out = appendUnicodeEscape(out, r)
	}
	return out
}

func appendUnicodeEscape(out []byte, r rune) []byte {
	out = append(out, '\\', 'u')
	hex := strconv.FormatInt(int64(r), 16)
	for range 4 - len(hex) {
		out = append(out, '0')
	}
	return append(out, hex...)
}

func writeAtomic(path string, content []byte, rename func(oldPath, newPath string) error) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+".")
	if err != nil {
		return fmt.Errorf("create a temporary file for %s: %w", path, err)
	}
	temporary := file.Name()
	defer func() {
		// After a successful rename the name is gone, so this only cleans
		// up after a failure.
		if removeErr := os.Remove(temporary); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) && err == nil {
			err = removeErr
		}
	}()
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", temporary, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync %s: %w", temporary, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", temporary, err)
	}
	// Temporary files are created with mode 0600. Keep the old file's mode.
	if info, err := os.Stat(path); err == nil {
		if err := os.Chmod(temporary, info.Mode().Perm()); err != nil {
			return fmt.Errorf("set the mode of %s: %w", temporary, err)
		}
	}
	if err := rename(temporary, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
