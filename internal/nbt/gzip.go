package nbt

import (
	"bytes"
	"compress/flate"
	"errors"
	"io"
	"sync"
)

const (
	gzipFlagHCRC    byte = 0x02
	gzipFlagExtra   byte = 0x04
	gzipFlagName    byte = 0x08
	gzipFlagComment byte = 0x10
)

var errGzipHeader = errors.New("gzip: invalid header")

// inflater holds a reusable flate reader and its source.
type inflater struct {
	source bytes.Reader
	reader io.ReadCloser
}

var inflaters = sync.Pool{New: func() any { return new(inflater) }}

// gunzip appends the data of the first gzip member to out.
//
// It matches how Python's GzipFile behaves for the nbt parser on item-sized
// data: the header CRC, the trailer CRC and length, and anything after the
// member are never checked, because Python stops reading once the NBT is
// parsed. A stream cut short keeps the data decoded before the cut, since
// Python hands that data to the parser before it notices the end. Corrupt
// deflate data is an error.
func gunzip(data []byte, out *bytes.Buffer) error {
	body, err := skipGzipHeader(data)
	if err != nil {
		return err
	}
	inf := inflaters.Get().(*inflater)
	defer func() {
		inf.source.Reset(nil)
		inflaters.Put(inf)
	}()
	inf.source.Reset(body)
	if inf.reader == nil {
		inf.reader = flate.NewReader(&inf.source)
	} else if err := inf.reader.(flate.Resetter).Reset(&inf.source, nil); err != nil {
		return err
	}
	_, err = out.ReadFrom(inf.reader)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	return nil
}

// skipGzipHeader returns the deflate data after a gzip header. It reads the
// same fields as Python's gzip._read_gzip_header.
func skipGzipHeader(data []byte) ([]byte, error) {
	if len(data) < 10 || data[0] != 0x1f || data[1] != 0x8b || data[2] != 8 {
		return nil, errGzipHeader
	}
	flags := data[3]
	rest := data[10:]
	if flags&gzipFlagExtra != 0 {
		if len(rest) < 2 {
			return nil, errGzipHeader
		}
		size := int(rest[0]) | int(rest[1])<<8
		rest = rest[2:]
		if len(rest) < size {
			return nil, errGzipHeader
		}
		rest = rest[size:]
	}
	for _, flag := range [...]byte{gzipFlagName, gzipFlagComment} {
		if flags&flag == 0 {
			continue
		}
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			return nil, errGzipHeader
		}
		rest = rest[end+1:]
	}
	if flags&gzipFlagHCRC != 0 {
		if len(rest) < 2 {
			return nil, errGzipHeader
		}
		rest = rest[2:]
	}
	return rest, nil
}
