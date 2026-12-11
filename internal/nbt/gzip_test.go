package nbt

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"sync"
	"testing"
)

// itemListPrefix starts a root compound with an "i" list of byte tags, so a
// payload that begins with it looks like the start of real item data.
var itemListPrefix = []byte("\x0a\x00\x00\x09\x00\x01i\x01\x7f\xff\xff\xff")

// gzipZeros returns a gzip member holding prefix followed by zero bytes, size
// bytes in all. Zeros compress very well, so a large size gives a small
// payload that inflates to a lot of data.
func gzipZeros(prefix []byte, size int64) []byte {
	var out bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	_, _ = zw.Write(prefix)
	chunk := make([]byte, 1<<20)
	for left := size - int64(len(prefix)); left > 0; {
		part := min(left, int64(len(chunk)))
		_, _ = zw.Write(chunk[:part])
		left -= part
	}
	_ = zw.Close()
	return out.Bytes()
}

// The payloads are built once because compressing 16 MiB is slow under the
// race detector.
var (
	// gzipBomb inflates to 1 MiB past the limit.
	gzipBomb = sync.OnceValue(func() []byte {
		return gzipZeros(itemListPrefix, maxInflated+1<<20)
	})
	// gzipAtLimit inflates to exactly the limit.
	gzipAtLimit = sync.OnceValue(func() []byte {
		return gzipZeros(itemListPrefix, maxInflated)
	})
)

func TestGzipBombIsMalformed(t *testing.T) {
	bomb := gzipBomb()
	if len(bomb) > 1<<20 {
		t.Fatalf("bomb payload is %d bytes, want a small one", len(bomb))
	}
	_, err := Decode(base64.StdEncoding.EncodeToString(bomb))
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("error = %v, want %v", err, ErrMalformed)
	}
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("error = %v, want cause %v", errors.Unwrap(err), errTooLarge)
	}
}

func TestGunzipStopsOneBytePastTheLimit(t *testing.T) {
	var out bytes.Buffer
	if err := gunzip(gzipBomb(), &out); !errors.Is(err, errTooLarge) {
		t.Fatalf("error = %v, want %v", err, errTooLarge)
	}
	if got := int64(out.Len()); got != maxInflated+1 {
		t.Fatalf("read %d bytes, want %d", got, maxInflated+1)
	}
}

func TestGunzipLimitAppliesToTruncatedStreams(t *testing.T) {
	// Cutting the trailer and a little deflate data still leaves far more
	// than the limit, so the cut must not hide the oversized data.
	bomb := gzipBomb()
	var out bytes.Buffer
	if err := gunzip(bomb[:len(bomb)-64], &out); !errors.Is(err, errTooLarge) {
		t.Fatalf("error = %v, want %v", err, errTooLarge)
	}
}

func TestGunzipAcceptsDataAtTheLimit(t *testing.T) {
	var out bytes.Buffer
	if err := gunzip(gzipAtLimit(), &out); err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	if got := int64(out.Len()); got != maxInflated {
		t.Fatalf("read %d bytes, want %d", got, maxInflated)
	}
}
