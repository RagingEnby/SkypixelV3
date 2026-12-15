package minecraft

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
	"unicode/utf8"
)

const (
	// protocolVersion is the client version sent in the handshake. 47 is
	// Minecraft 1.8, which every later server still answers.
	protocolVersion int32 = 47
	// maxStringChars and maxStringBytes are the protocol's string limits.
	maxStringChars int = 32767
	maxStringBytes int = 131068
	// maxPacketBytes stops a server from making the client read without end.
	// A status string cannot be longer than maxStringBytes anyway.
	maxPacketBytes int = 2 << 20

	packetStatus byte = 0
	packetPing   byte = 1
	// nextStateStatus is the handshake's "intention to query status".
	nextStateStatus int32 = 1
)

var (
	errNoResponse  = errors.New("the server did not respond with any information")
	errVarIntRange = errors.New("the received varint is outside the range of a 32-bit int")
	errVarIntLong  = errors.New("the received varint has too many bytes for a 32-bit int")
)

// appendVarInt appends value in the protocol's variable-length encoding:
// seven bits per byte, lowest group first, with the high bit set on every
// byte but the last. Negative values use their 32-bit two's complement.
func appendVarInt(dst []byte, value int32) []byte {
	remaining := uint32(value)
	for remaining&^0x7F != 0 {
		dst = append(dst, byte(remaining&0x7F)|0x80)
		remaining >>= 7
	}
	return append(dst, byte(remaining))
}

// appendString appends a UTF-8 string with its byte length as a varint.
func appendString(dst []byte, value string) ([]byte, error) {
	if utf8.RuneCountInString(value) > maxStringChars {
		return nil, fmt.Errorf("a protocol string holds at most %d characters", maxStringChars)
	}
	dst = appendVarInt(dst, int32(len(value)))
	return append(dst, value...), nil
}

// frame prefixes a packet body with its length.
func frame(body []byte) []byte {
	packet := make([]byte, 0, len(body)+5)
	packet = appendVarInt(packet, int32(len(body)))
	return append(packet, body...)
}

// handshakePacket builds the first packet, which names the server address
// the client used and asks for the status state.
func handshakePacket(host string, port uint16) ([]byte, error) {
	body := appendVarInt(nil, 0)
	body = appendVarInt(body, protocolVersion)
	body, err := appendString(body, host)
	if err != nil {
		return nil, err
	}
	body = binary.BigEndian.AppendUint16(body, port)
	body = appendVarInt(body, nextStateStatus)
	return frame(body), nil
}

// statusRequestPacket asks for the status JSON.
func statusRequestPacket() []byte {
	return frame([]byte{packetStatus})
}

// pingPacket carries a token that the server sends back.
func pingPacket(token int64) []byte {
	body := []byte{packetPing}
	body = binary.BigEndian.AppendUint64(body, uint64(token))
	return frame(body)
}

// readVarInt reads one varint from r.
func readVarInt(r io.ByteReader) (int32, error) {
	var result uint64
	for i := range 5 {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		result |= uint64(b&0x7F) << (7 * i)
		if result > 0xFFFFFFFF {
			return 0, errVarIntRange
		}
		if b&0x80 == 0 {
			return int32(uint32(result)), nil
		}
	}
	return 0, errVarIntLong
}

// deadlineConn gives every read its own time limit, as mcstatus does. A
// server that keeps sending a little data is not cut off by one total limit.
type deadlineConn struct {
	conn    net.Conn
	timeout time.Duration
}

func (d *deadlineConn) Read(p []byte) (int, error) {
	if err := d.conn.SetReadDeadline(time.Now().Add(d.timeout)); err != nil {
		return 0, err
	}
	return d.conn.Read(p)
}

func (d *deadlineConn) Write(p []byte) (int, error) {
	if err := d.conn.SetWriteDeadline(time.Now().Add(d.timeout)); err != nil {
		return 0, err
	}
	return d.conn.Write(p)
}

// readPacket reads one length-prefixed packet and returns its body.
func readPacket(r *bufio.Reader) ([]byte, error) {
	length, err := readVarInt(r)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errNoResponse
		}
		return nil, err
	}
	if length < 0 {
		return nil, fmt.Errorf("the length prefix of a packet must not be negative, got %d", length)
	}
	if int(length) > maxPacketBytes {
		return nil, fmt.Errorf("the server sent a packet of %d bytes, and the limit is %d", length, maxPacketBytes)
	}
	body := make([]byte, length)
	if read, err := io.ReadFull(r, body); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf(
				"the server stopped responding (got %d bytes, but expected %d bytes)", read, length)
		}
		return nil, err
	}
	return body, nil
}

// packetReader reads the fields of one packet body.
type packetReader struct {
	data []byte
	pos  int
}

func (p *packetReader) ReadByte() (byte, error) {
	if p.pos >= len(p.data) {
		return 0, errors.New("the packet ended before all of its fields")
	}
	b := p.data[p.pos]
	p.pos++
	return b, nil
}

func (p *packetReader) read(length int) ([]byte, error) {
	if length > len(p.data)-p.pos {
		got := len(p.data) - p.pos
		p.pos = len(p.data)
		return nil, fmt.Errorf("the packet holds %d more bytes, but a field needs %d", got, length)
	}
	field := p.data[p.pos : p.pos+length]
	p.pos += length
	return field, nil
}

// readString reads a UTF-8 string with its byte length as a varint. The bytes
// are returned as sent. The caller checks that they are valid UTF-8.
func (p *packetReader) readString() ([]byte, error) {
	length, err := readVarInt(p)
	if err != nil {
		return nil, err
	}
	if length < 0 {
		return nil, fmt.Errorf("the length prefix of a string must not be negative, got %d", length)
	}
	if int(length) > maxStringBytes {
		return nil, fmt.Errorf("a string holds at most %d bytes, got %d", maxStringBytes, length)
	}
	return p.read(int(length))
}

func (p *packetReader) readInt64() (int64, error) {
	field, err := p.read(8)
	if err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(field)), nil
}
