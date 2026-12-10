// Package minecraft asks a Minecraft Java Edition server for its status with
// the Server List Ping protocol. It replaces the mcstatus library that the
// Python bot used and gives the same values.
package minecraft

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	// LookupTimeout limits the SRV lookup, the connection attempt, and each
	// read from the server.
	LookupTimeout time.Duration = 10 * time.Second
	// StatusAttempts is how often GetStatus tries before it gives up.
	StatusAttempts int = 3
	// DefaultPort is used when the address has no port and no SRV record.
	DefaultPort uint16 = 25565

	// exchangeTries is how often mcstatus repeats the handshake and the
	// request on one connection before it reports the last error.
	exchangeTries int = 3
)

// LookupError says that the status lookup failed: the DNS query, the
// connection, a timeout, or an answer that breaks the protocol. These are the
// failures Python raised as OSError or DNSException. GetStatus retries them,
// and the MOTD tracker falls back to the status API when it gets one.
type LookupError struct {
	// Host is the address the caller asked for.
	Host string
	Err  error
}

func (e *LookupError) Error() string {
	return fmt.Sprintf("the status lookup for %s failed: %v", e.Host, e.Err)
}

func (e *LookupError) Unwrap() error { return e.Err }

// IsLookupError reports whether err is a LookupError.
func IsLookupError(err error) bool {
	var lookup *LookupError
	return errors.As(err, &lookup)
}

// AddressError says that a server address cannot be parsed.
type AddressError struct {
	Address string
	Reason  string
}

func (e *AddressError) Error() string {
	return fmt.Sprintf("invalid server address %s: %s", strconv.Quote(e.Address), e.Reason)
}

// ErrAttempts is returned when the attempt count is below one.
var ErrAttempts = errors.New("the status attempt count must be a positive integer")

// SRVResolver looks up SRV records. *net.Resolver implements it.
type SRVResolver interface {
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// Dialer opens connections. *net.Dialer implements it.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// Client pings Minecraft servers. It holds no connections between calls and
// is safe for concurrent use.
type Client struct {
	resolver SRVResolver
	dialer   Dialer
	timeout  time.Duration
	logger   *slog.Logger
	// sleep and newToken are replaced in tests.
	sleep    func(ctx context.Context, d time.Duration) error
	newToken func() int64
}

// New returns a client that uses the system resolver.
func New(logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		resolver: net.DefaultResolver,
		dialer:   &net.Dialer{},
		timeout:  LookupTimeout,
		logger:   logger.With("component", "minecraft"),
		sleep:    sleepContext,
		newToken: rand.Int64,
	}
}

// GetStatus pings a Minecraft server with StatusAttempts attempts.
func (c *Client) GetStatus(ctx context.Context, host string) (*Status, error) {
	return c.GetStatusAttempts(ctx, host, StatusAttempts)
}

// GetStatusAttempts pings a Minecraft server, retrying DNS, connection, and
// protocol errors. It returns the last error once every attempt has failed.
// The error is a LookupError for the failures it retried, a
// MalformedStatusError or an AddressError for those it did not, or ctx.Err().
//
// host is an address as typed into Minecraft's server list: a name or an IP,
// with an optional port.
func (c *Client) GetStatusAttempts(ctx context.Context, host string, attempts int) (*Status, error) {
	if attempts < 1 {
		return nil, ErrAttempts
	}
	for attempt := 1; ; attempt++ {
		status, err := c.statusOnce(ctx, host)
		if err == nil {
			return status, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !IsLookupError(err) || attempt == attempts {
			return nil, err
		}
		c.logger.Warn(
			fmt.Sprintf("The status lookup for %s failed. Retrying attempt %d.", host, attempt+1),
			"error", err)
		delay := min(time.Duration(1<<(attempt-1))*time.Second, 5*time.Second)
		if err := c.sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
}

// Ping measures how long the server takes to answer a ping packet. Most
// servers that are not vanilla answer a ping only after a status request, so
// prefer the latency in Status.
func (c *Client) Ping(ctx context.Context, host string) (time.Duration, error) {
	var latency time.Duration
	err := c.exchange(ctx, host, func(conn *connection) error {
		token := c.newToken()
		start := time.Now()
		if err := conn.write(pingPacket(token)); err != nil {
			return err
		}
		body, err := conn.readPacket()
		if err != nil {
			return err
		}
		latency = time.Since(start)
		return checkPingResponse(body, token)
	})
	return latency, err
}

func (c *Client) statusOnce(ctx context.Context, host string) (*Status, error) {
	var status *Status
	err := c.exchange(ctx, host, func(conn *connection) error {
		if err := conn.write(statusRequestPacket()); err != nil {
			return err
		}
		start := time.Now()
		body, err := conn.readPacket()
		if err != nil {
			return err
		}
		parsed, err := parseStatusPacket(body, time.Since(start))
		if err != nil {
			return err
		}
		status = parsed
		return nil
	})
	return status, err
}

// exchange resolves host, connects, and runs request after a handshake. Like
// mcstatus, it repeats the handshake and the request on the same connection
// up to exchangeTries times and reports the last error.
func (c *Client) exchange(ctx context.Context, host string, request func(conn *connection) error) error {
	target, port, err := c.lookup(ctx, host)
	if err != nil {
		return c.classify(ctx, host, err)
	}
	handshake, err := handshakePacket(target, port)
	if err != nil {
		return &AddressError{Address: host, Reason: err.Error()}
	}
	conn, err := c.connect(ctx, target, port)
	if err != nil {
		return c.classify(ctx, host, err)
	}
	defer conn.close()

	for range exchangeTries {
		err = conn.write(handshake)
		if err == nil {
			err = request(conn)
		}
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return c.classify(ctx, host, err)
}

// classify turns an error from one attempt into the error callers see.
func (c *Client) classify(ctx context.Context, host string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var malformedStatus *MalformedStatusError
	var address *AddressError
	if errors.As(err, &malformedStatus) || errors.As(err, &address) {
		return err
	}
	return &LookupError{Host: host, Err: err}
}

// lookup mimics the address field of Minecraft's server list. An address
// with a port is used as is. Otherwise the SRV record names the server, and
// without one the default port applies.
func (c *Client) lookup(ctx context.Context, address string) (string, uint16, error) {
	host, port, hasPort, err := parseAddress(address)
	if err != nil {
		return "", 0, err
	}
	if hasPort {
		return host, port, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_, records, err := c.resolver.LookupSRV(lookupCtx, "minecraft", "tcp", host)
	if len(records) > 0 {
		return strings.TrimRight(records[0].Target, "."), records[0].Port, nil
	}
	var dnsError *net.DNSError
	if err == nil || (errors.As(err, &dnsError) && dnsError.IsNotFound) {
		return host, DefaultPort, nil
	}
	return "", 0, fmt.Errorf("look up the SRV record of %s: %w", host, err)
}

// parseAddress splits "host" or "host:port" the way Python's urlparse does,
// which is what mcstatus used: the host is lowercased, and an IPv6 address
// with a port needs brackets.
func parseAddress(address string) (host string, port uint16, hasPort bool, err error) {
	invalid := func(reason string) (string, uint16, bool, error) {
		return "", 0, false, &AddressError{Address: address, Reason: reason}
	}
	location := address
	if end := strings.IndexAny(location, "/?#"); end >= 0 {
		location = location[:end]
	}
	if at := strings.LastIndexByte(location, '@'); at >= 0 {
		location = location[at+1:]
	}
	var portText string
	if open := strings.IndexByte(location, '['); open >= 0 {
		bracketed := location[open+1:]
		closing := strings.IndexByte(bracketed, ']')
		if closing < 0 {
			return invalid("the IPv6 address has no closing bracket")
		}
		host = bracketed[:closing]
		_, portText, _ = strings.Cut(bracketed[closing+1:], ":")
	} else {
		host, portText, _ = strings.Cut(location, ":")
	}
	host = strings.ToLower(host)
	if host == "" {
		return invalid("it has no host")
	}
	if portText == "" {
		return host, 0, false, nil
	}
	for i := range len(portText) {
		if portText[i] < '0' || portText[i] > '9' {
			return invalid("the port is not a number")
		}
	}
	number, convErr := strconv.ParseUint(portText, 10, 16)
	if convErr != nil {
		return invalid("the port is out of range")
	}
	return host, uint16(number), true, nil
}

// connection is one TCP connection to a server.
type connection struct {
	conn   net.Conn
	limit  *deadlineConn
	reader *bufio.Reader
	stop   func() bool
}

func (c *Client) connect(ctx context.Context, host string, port uint16) (*connection, error) {
	dialCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	conn, err := c.dialer.DialContext(dialCtx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		return nil, err
	}
	limit := &deadlineConn{conn: conn, timeout: c.timeout}
	return &connection{
		conn:   conn,
		limit:  limit,
		reader: bufio.NewReader(limit),
		// Closing the connection wakes up a read or write that is waiting
		// when the caller gives up.
		stop: context.AfterFunc(ctx, func() { _ = conn.Close() }),
	}, nil
}

func (c *connection) close() {
	c.stop()
	_ = c.conn.Close()
}

func (c *connection) write(packet []byte) error {
	_, err := c.limit.Write(packet)
	return err
}

func (c *connection) readPacket() ([]byte, error) {
	return readPacket(c.reader)
}

func checkPingResponse(body []byte, token int64) error {
	packet := &packetReader{data: body}
	id, err := readVarInt(packet)
	if err != nil {
		return err
	}
	if id != int32(packetPing) {
		return errors.New("received an invalid ping response packet")
	}
	received, err := packet.readInt64()
	if err != nil {
		return err
	}
	if received != token {
		return fmt.Errorf("received a mangled ping response (expected token %d, got %d)", token, received)
	}
	return nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
