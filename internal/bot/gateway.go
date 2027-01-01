package bot

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
)

// ConnectTimeout bounds one attempt to open the gateway connection, like the
// 60 second wait_for around disnake's DiscordWebSocket.from_client.
const ConnectTimeout time.Duration = 60 * time.Second

// ErrConnectTimeout is an attempt that ran out of ConnectTimeout, like the
// asyncio.TimeoutError disnake retried after.
var ErrConnectTimeout = errors.New("the gateway connection timed out")

// ConnectionClosedError is disnake's ConnectionClosed: the gateway closed
// the connection with a code that a reconnect cannot fix.
type ConnectionClosedError struct {
	Code int
	Err  error
}

func (e *ConnectionClosedError) Error() string {
	return fmt.Sprintf("Shard ID None WebSocket closed with %d: %s", e.Code, closeReason(e.Code))
}

func (e *ConnectionClosedError) Unwrap() error { return e.Err }

// closeReason is disnake's GATEWAY_CLOSE_EVENT_REASONS.
func closeReason(code int) string {
	switch code {
	case 4000:
		return "Unknown error"
	case 4001:
		return "Unknown opcode"
	case 4002:
		return "Decode error"
	case 4003:
		return "Not authenticated"
	case 4004:
		return "Authentication failed"
	case 4005:
		return "Already authenticated"
	case 4007:
		return "Invalid sequence"
	case 4008:
		return "Rate limited"
	case 4009:
		return "Session timed out"
	case 4010:
		return "Invalid Shard"
	case 4011:
		return "Sharding required - you are required to shard your connection in order to connect."
	case 4012:
		return "Invalid API version"
	case 4013:
		return "Invalid intents"
	case 4014:
		return "Disallowed intents - you tried to specify an intent that you have not enabled or are not approved for."
	}
	return "Unknown reason"
}

// PrivilegedIntentsError is disnake's PrivilegedIntentsRequired: the gateway
// closed with 4014 because the members intent is not enabled for the bot.
type PrivilegedIntentsError struct {
	Err error
}

func (e *PrivilegedIntentsError) Error() string {
	return "Shard ID None is requesting privileged intents that have not been explicitly enabled in the " +
		"developer portal. It is recommended to go to https://discord.com/developers/applications/ " +
		"and explicitly enable the privileged intents within your application's page. If this is not " +
		"possible, then consider disabling the privileged intents instead."
}

func (e *PrivilegedIntentsError) Unwrap() error { return e.Err }

// fatalCloseCode reports the close codes that disnake's gateway could not
// handle, so its connect stopped instead of retrying. 1000 is missing: the
// bot only sends it when it closes, and disnake retried after a 1000 that
// the gateway sent.
func fatalCloseCode(code int) bool {
	switch code {
	case 4004, 4010, 4011, 4012, 4013, 4014:
		return true
	}
	return false
}

// fatalConnectError returns the error that stops connection attempts, or
// nil when disnake would have retried. first is the first attempt; dialed
// reports whether the attempt got as far as dialing the gateway.
func fatalConnectError(err error, first bool, dialed bool) error {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && fatalCloseCode(closeErr.Code) {
		if closeErr.Code == 4014 {
			return &PrivilegedIntentsError{Err: err}
		}
		return &ConnectionClosedError{Code: closeErr.Code, Err: err}
	}
	if first && !dialed {
		// disnake asked for the gateway URL once, before its retry loop,
		// and a failure there stopped the bot. discordgo asks again after a
		// failed dial, which disnake's retries never did, so only the first
		// request is fatal.
		return fmt.Errorf("connect to Discord: %w", err)
	}
	return nil
}

// backoff is disnake's ExponentialBackoff with base 1 and integral False.
type backoff struct {
	exp  int
	last time.Time
	now  func() time.Time
	// uniform returns a number from 0 to limit, like random.uniform(0, limit).
	uniform func(limit float64) float64
}

func newBackoff() *backoff {
	return &backoff{
		last:    time.Now(),
		now:     time.Now,
		uniform: func(limit float64) float64 { return rand.Float64() * limit },
	}
}

// delay returns the next wait: up to 2 seconds, then up to 4, doubling to
// at most 1024. After more than 2048 seconds without a retry it starts
// over.
func (b *backoff) delay() time.Duration {
	now := b.now()
	interval := now.Sub(b.last)
	b.last = now
	if interval > 2048*time.Second {
		b.exp = 0
	}
	b.exp = min(b.exp+1, 10)
	seconds := b.uniform(float64(int(1) << b.exp))
	return time.Duration(seconds * float64(time.Second))
}

// gatewayConns tracks the connections that one attempt to open the gateway
// dials. discordgo's Open holds the session lock and reads without a
// deadline, so the only way to stop a stalled handshake is to close its
// connection.
type gatewayConns struct {
	mu sync.Mutex
	// attempt is the running attempt's context, or nil between attempts.
	attempt context.Context
	conns   []net.Conn
	dialed  bool
}

// netDial is websocket.Dialer.NetDialContext.
type netDial func(ctx context.Context, network string, address string) (net.Conn, error)

// wrap returns a copy of dialer whose dials the tracker sees. It copies the
// dialer because discordgo's default is websocket.DefaultDialer, which other
// sessions share.
func (g *gatewayConns) wrap(dialer *websocket.Dialer) *websocket.Dialer {
	wrapped := *dialer
	next := netDial(dialer.NetDialContext)
	if next == nil && dialer.NetDial != nil {
		plain := dialer.NetDial
		next = func(_ context.Context, network string, address string) (net.Conn, error) {
			return plain(network, address)
		}
	}
	if next == nil {
		var netDialer net.Dialer
		next = netDialer.DialContext
	}
	wrapped.NetDial = nil
	wrapped.NetDialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		return g.dial(ctx, next, network, address)
	}
	return &wrapped
}

func (g *gatewayConns) dial(ctx context.Context, next netDial, network string, address string) (net.Conn, error) {
	g.mu.Lock()
	attempt := g.attempt
	if attempt != nil {
		g.dialed = true
	}
	g.mu.Unlock()
	if attempt == nil {
		return next(ctx, network, address)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(attempt, cancel)
	defer stop()
	conn, err := next(ctx, network, address)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := attempt.Err(); err != nil {
		// The attempt ended while the dial ran, after abort closed the
		// connections it knew.
		_ = conn.Close()
		return nil, err
	}
	g.conns = append(g.conns, conn)
	return conn, nil
}

// begin starts tracking the dials of an attempt that ends with ctx.
func (g *gatewayConns) begin(ctx context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.attempt, g.conns, g.dialed = ctx, nil, false
}

// abort closes the connections the attempt dialed. Call it after the
// attempt's context ended, so later dials of the attempt fail.
func (g *gatewayConns) abort() {
	g.mu.Lock()
	conns := g.conns
	g.conns = nil
	g.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// end stops tracking and reports whether the attempt dialed the gateway.
func (g *gatewayConns) end() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	dialed := g.dialed
	g.attempt, g.conns, g.dialed = nil, nil, false
	return dialed
}

// signalGrace is how long a signal waits for a running gateway handshake
// before closing its connection. A gateway that answers finishes the
// handshake in that time, so the bot closes the connection normally with
// code 1000, as disnake did once it had sent IDENTIFY. Closing it at once
// could break a session that Open had just finished.
const signalGrace = time.Second

// openGateway runs one Session.Open. When the attempt takes longer than the
// connect timeout, or ctx ends and Open does not finish within signalGrace,
// it closes the connection the attempt dialed, which ends Open. It reports
// whether the attempt dialed the gateway.
func (b *Bot) openGateway(ctx context.Context) (bool, error) {
	attempt, cancel := context.WithTimeout(ctx, b.connectTimeout)
	defer cancel()
	b.gateway.begin(attempt)
	done := make(chan error, 1)
	go func() {
		done <- b.Session.OpenWithOptions(discordgo.WithContext(attempt), discordgo.WithRetryOnRatelimit(false))
	}()
	var err error
	select {
	case err = <-done:
		return b.gateway.end(), err
	case <-attempt.Done():
	}
	// New dials of the attempt fail from here on, since its context ended.
	if ctx.Err() != nil {
		grace := time.NewTimer(signalGrace)
		defer grace.Stop()
		select {
		case err = <-done:
			return b.gateway.end(), err
		case <-grace.C:
		}
	}
	b.gateway.abort()
	// Wait for Open to release the session lock before retrying or closing.
	err = <-done
	if err != nil && ctx.Err() == nil {
		err = fmt.Errorf("%w: %w", ErrConnectTimeout, err)
	}
	return b.gateway.end(), err
}

// serveGateway keeps every Open under the same timeout and cancellation
// rules. discordgo retains the session ID and sequence for RESUME, but its
// automatic reconnect would hold the session lock indefinitely on a silent
// socket, blocking Close.
func (b *Bot) serveGateway(ctx context.Context) error {
	disconnected := make(chan struct{}, 1)
	remove := b.Session.AddHandler(func(_ *discordgo.Session, _ *discordgo.Disconnect) {
		select {
		case disconnected <- struct{}{}:
		default:
		}
	})
	defer remove()

	delay := b.newConnectBackoff()
	for first := true; ctx.Err() == nil; first = false {
		dialed, err := b.openGateway(ctx)
		if ctx.Err() != nil {
			return nil
		}
		// The heartbeat and reader can both report a disconnect.
		if err == nil || errors.Is(err, discordgo.ErrWSAlreadyOpen) {
			select {
			case <-ctx.Done():
				return nil
			case <-disconnected:
				continue
			}
		}
		if fatal := fatalConnectError(err, first, dialed); fatal != nil {
			return fatal
		}
		wait := delay()
		b.discordLogger.Error(fmt.Sprintf("Attempting a reconnect in %.2fs", wait.Seconds()), "error", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	return nil
}
