package bot

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
)

// gatewayScript is what the fake gateway does with one connection after the
// websocket upgrade.
type gatewayScript func(conn *websocket.Conn)

// readyScript sends HELLO, answers IDENTIFY with READY, then reads until the
// bot closes the connection.
func readyScript(conn *websocket.Conn) {
	if conn.WriteJSON(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}}) != nil {
		return
	}
	for {
		var frame struct {
			Op int `json:"op"`
		}
		if conn.ReadJSON(&frame) != nil {
			return
		}
		if frame.Op != 2 {
			continue
		}
		ready := map[string]any{"op": 0, "t": "READY", "s": 1, "d": map[string]any{
			"v":           10,
			"user":        map[string]any{"id": "5", "username": "Skypixel", "discriminator": "0", "bot": true},
			"guilds":      []any{},
			"session_id":  "session",
			"application": map[string]any{"id": "5", "flags": 0},
		}}
		if conn.WriteJSON(ready) != nil {
			return
		}
	}
}

// silentScript opens the socket and never sends HELLO, like a gateway that
// stalls in the handshake. It returns when the bot closes the connection.
func silentScript(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// closeScript sends HELLO and closes the connection with code after
// IDENTIFY.
func closeScript(code int) gatewayScript {
	return func(conn *websocket.Conn) {
		if conn.WriteJSON(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}}) != nil {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(time.Second))
		_, _, _ = conn.ReadMessage()
	}
}

// fakeGateway serves a websocket gateway. Connection n runs scripts[n], and
// connections past the last script run the last one.
type fakeGateway struct {
	address     string
	connections atomic.Int32
	opened      chan struct{}
}

func startFakeGateway(t *testing.T, scripts ...gatewayScript) *fakeGateway {
	t.Helper()
	gateway := &fakeGateway{opened: make(chan struct{}, 10)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(gateway.connections.Add(1))
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		gateway.opened <- struct{}{}
		scripts[min(n, len(scripts))-1](conn)
	}))
	t.Cleanup(server.Close)
	gateway.address = server.Listener.Addr().String()
	return gateway
}

// connectTo points the bot's gateway connection at gateway. Each dial first
// runs before, which can fail it.
func (tb *testBot) connectTo(gateway *fakeGateway, before func() error) {
	tb.api.on("GET /gateway", func(apiRequest) apiResponse {
		return apiResponse{Body: map[string]any{"url": "ws://gateway.discord.test"}}
	})
	tb.Session.Dialer = &websocket.Dialer{
		NetDialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			if before != nil {
				if err := before(); err != nil {
					return nil, err
				}
			}
			return (&net.Dialer{}).DialContext(ctx, network, gateway.address)
		},
		HandshakeTimeout: 10 * time.Second,
	}
}

// runBot runs the bot until the returned cancel or the end of the test. The
// channel gets Run's error.
func (tb *testBot) runBot(t *testing.T) (context.CancelFunc, <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- tb.Run(ctx) }()
	return cancel, done
}

func waitRun(t *testing.T, done <-chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatalf("Run did not return within %v", within)
		return nil
	}
}

// disnake retried a failed first connection after an exponential backoff
// and logged "Attempting a reconnect in N.NNs". A dial that fails and a
// handshake that times out are both retried.
func TestTheFirstConnectionRetriesAfterABackoff(t *testing.T) {
	tb := newTestBot(t)
	gateway := startFakeGateway(t, silentScript, readyScript)
	var dials atomic.Int32
	tb.connectTo(gateway, func() error {
		if dials.Add(1) == 1 {
			return errors.New("connection refused")
		}
		return nil
	})
	tb.connectTimeout = 200 * time.Millisecond
	var backoffs atomic.Int32
	tb.newConnectBackoff = func() func() time.Duration {
		return func() time.Duration {
			backoffs.Add(1)
			return 10 * time.Millisecond
		}
	}
	cancel, done := tb.runBot(t)
	waitFor(t, "READY", func() bool { return tb.applicationID() == "5" })
	if dials.Load() != 3 || gateway.connections.Load() != 2 || backoffs.Load() != 2 {
		t.Fatalf("%d dials, %d connections, %d backoffs", dials.Load(), gateway.connections.Load(), backoffs.Load())
	}
	var retries []error
	for _, line := range tb.logs.Lines(slog.LevelError) {
		if line.Message == "Attempting a reconnect in 0.01s" {
			retries = append(retries, line.Error)
		}
	}
	if len(retries) != 2 || retries[0] == nil || !strings.Contains(retries[0].Error(), "connection refused") ||
		!errors.Is(retries[1], ErrConnectTimeout) {
		t.Fatalf("retries %v", retries)
	}
	// discordgo drops the gateway URL after a failed dial and fetches it
	// again. The timed-out handshake had dialed, so the third attempt
	// reused it.
	if requests := tb.api.find("GET", "/gateway"); len(requests) != 2 {
		t.Fatalf("%d gateway URL requests", len(requests))
	}
	cancel()
	if err := waitRun(t, done, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A signal while the gateway stalls in the handshake stops the bot after
// signalGrace, as closing the client ended disnake's connect loop.
func TestASignalStopsAStalledHandshake(t *testing.T) {
	tb := newTestBot(t)
	gateway := startFakeGateway(t, silentScript)
	tb.connectTo(gateway, nil)
	cancel, done := tb.runBot(t)
	<-gateway.opened
	start := time.Now()
	cancel()
	if err := waitRun(t, done, signalGrace+2*time.Second); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > signalGrace+time.Second {
		t.Fatalf("Run took %v to stop", elapsed)
	}
	if !tb.IsClosed() || !hasMessage(tb.logs, slog.LevelInfo, "The bot has shut down.") {
		t.Fatal("the bot did not close")
	}
}

// disnake had a websocket to close once it sent IDENTIFY, so a signal after
// that closed the connection with code 1000. discordgo's Open still waits
// for the next packet then, and a signal while it waits must not break the
// connection that Open is about to finish.
func TestASignalAfterIdentifyClosesNormally(t *testing.T) {
	tb := newTestBot(t)
	identified := make(chan struct{})
	release := make(chan struct{})
	closeCodes := make(chan int, 1)
	gateway := startFakeGateway(t, func(conn *websocket.Conn) {
		if conn.WriteJSON(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}}) != nil {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		close(identified)
		<-release
		if conn.WriteJSON(map[string]any{"op": 0, "t": "RESUMED", "s": 1, "d": map[string]any{}}) != nil {
			return
		}
		for {
			_, _, err := conn.ReadMessage()
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				closeCodes <- closeErr.Code
			}
			if err != nil {
				return
			}
		}
	})
	tb.connectTo(gateway, nil)
	cancel, done := tb.runBot(t)
	<-identified
	cancel()
	time.Sleep(50 * time.Millisecond)
	close(release)
	if err := waitRun(t, done, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-closeCodes:
		if code != websocket.CloseNormalClosure {
			t.Fatalf("close code %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("the bot did not close the connection with a close frame")
	}
}

// A signal during the wait between two attempts stops the bot too.
func TestASignalStopsTheBackoff(t *testing.T) {
	tb := newTestBot(t)
	gateway := startFakeGateway(t, readyScript)
	tb.connectTo(gateway, func() error { return errors.New("connection refused") })
	tb.newConnectBackoff = func() func() time.Duration {
		return func() time.Duration { return time.Hour }
	}
	cancel, done := tb.runBot(t)
	waitFor(t, "a retry", func() bool { return hasMessage(tb.logs, slog.LevelError, "Attempting a reconnect in 3600.00s") })
	cancel()
	if err := waitRun(t, done, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

// disnake stopped instead of retrying after the close codes its gateway
// could not handle, with ConnectionClosed or PrivilegedIntentsRequired.
func TestCloseCodesThatStopTheFirstConnection(t *testing.T) {
	for _, test := range []struct {
		code int
		want string
	}{
		{4004, "Shard ID None WebSocket closed with 4004: Authentication failed"},
		{4013, "Shard ID None WebSocket closed with 4013: Invalid intents"},
		{4014, "Shard ID None is requesting privileged intents that have not been explicitly enabled in the developer portal. " +
			"It is recommended to go to https://discord.com/developers/applications/ and explicitly enable the privileged intents " +
			"within your application's page. If this is not possible, then consider disabling the privileged intents instead."},
	} {
		t.Run(test.want[:40], func(t *testing.T) {
			tb := newTestBot(t)
			gateway := startFakeGateway(t, closeScript(test.code))
			tb.connectTo(gateway, nil)
			cancel, done := tb.runBot(t)
			defer cancel()
			err := waitRun(t, done, 5*time.Second)
			var closeErr *websocket.CloseError
			if err == nil || err.Error() != test.want || !errors.As(err, &closeErr) || closeErr.Code != test.code {
				t.Fatalf("error %v", err)
			}
			if gateway.connections.Load() != 1 || !tb.IsClosed() {
				t.Fatalf("%d connections, closed %v", gateway.connections.Load(), tb.IsClosed())
			}
		})
	}
	// A close code that a reconnect can fix is retried.
	tb := newTestBot(t)
	gateway := startFakeGateway(t, closeScript(4000), readyScript)
	tb.connectTo(gateway, nil)
	tb.newConnectBackoff = func() func() time.Duration { return func() time.Duration { return 0 } }
	cancel, done := tb.runBot(t)
	waitFor(t, "READY", func() bool { return tb.applicationID() == "5" })
	cancel()
	if err := waitRun(t, done, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// disnake fetched the gateway URL once, before its retry loop, so a failure
// there stopped the bot.
func TestAFailedGatewayURLRequestStopsTheFirstConnection(t *testing.T) {
	tb := newTestBot(t)
	tb.api.on("GET /gateway", func(apiRequest) apiResponse {
		return apiResponse{Status: http.StatusInternalServerError, Body: map[string]any{"message": "500: Internal Server Error", "code": 0}}
	})
	cancel, done := tb.runBot(t)
	defer cancel()
	err := waitRun(t, done, 5*time.Second)
	var restErr *discordgo.RESTError
	if err == nil || !strings.HasPrefix(err.Error(), "connect to Discord: ") || !errors.As(err, &restErr) {
		t.Fatalf("error %v", err)
	}
	if !tb.IsClosed() || len(tb.api.find("GET", "/gateway")) != 1 {
		t.Fatal("the bot retried or did not close")
	}
}

// disnake held its command sync lock from login until the sync ended. A
// guild command that arrives before the sync starts must not look unknown
// and wipe the server's commands.
func TestAGuildCommandBeforeTheSyncDoesNotWipeTheServer(t *testing.T) {
	tb := newTestBot(t)
	tb.appID.Store("5")
	ran := make(chan struct{}, 1)
	if err := tb.AddCommand(&Command{
		Definition: &discordgo.ApplicationCommand{Name: "Execute", Type: discordgo.MessageApplicationCommand},
		GuildIDs:   []int64{9},
		Handler: func(context.Context, *Interaction) error {
			ran <- struct{}{}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	gateway := startFakeGateway(t, silentScript)
	tb.connectTo(gateway, nil)
	cancel, done := tb.runBot(t)
	<-gateway.opened
	tb.interaction(t, `{"id":"100","application_id":"5","type":2,"token":"tok","guild_id":"9","member":{"user":{"id":"1"}},
		"authorizing_integration_owners":{"0":"9"},
		"data":{"id":"50","name":"Execute","type":3,"target_id":"7","guild_id":"9"}}`)
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatalf("the command did not run; requests %+v", tb.api.all())
	}
	if puts := tb.api.find("PUT", "/applications/5/guilds/9/commands"); len(puts) != 0 {
		t.Fatalf("the server's commands were overwritten: %+v", puts)
	}
	cancel()
	if err := waitRun(t, done, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestBackoffFollowsDisnake(t *testing.T) {
	now := time.Unix(1000, 0)
	b := &backoff{
		last:    now,
		now:     func() time.Time { return now },
		uniform: func(limit float64) float64 { return limit },
	}
	var got []time.Duration
	for range 12 {
		now = now.Add(time.Second)
		got = append(got, b.delay())
	}
	want := []time.Duration{2, 4, 8, 16, 32, 64, 128, 256, 512, 1024, 1024, 1024}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("delays %v", got)
		}
	}
	// More than 2048 seconds since the last retry starts over.
	now = now.Add(2049 * time.Second)
	if delay := b.delay(); delay != 2*time.Second {
		t.Fatalf("delay after a quiet period %v", delay)
	}
	b.uniform = func(float64) float64 { return 0.5 }
	if delay := b.delay(); delay != 500*time.Millisecond {
		t.Fatalf("delay %v", delay)
	}
}

// Drop an established session, then leave its first reconnect waiting for HELLO.
func stallReconnect(t *testing.T, tb *testBot, next gatewayScript) (context.CancelFunc, <-chan error) {
	t.Helper()
	first := make(chan *websocket.Conn, 1)
	g := startFakeGateway(t, func(c *websocket.Conn) {
		first <- c
		readyScript(c)
	}, silentScript, next)
	tb.connectTo(g, nil)
	cancel, done := tb.runBot(t)
	waitFor(t, "initial heartbeat", func() bool {
		tb.Session.RLock()
		defer tb.Session.RUnlock()
		return tb.Session.DataReady
	})
	<-g.opened
	_ = (<-first).Close()
	select {
	case <-g.opened:
	case <-time.After(4 * time.Second):
		t.Fatal("gateway did not reconnect")
	}
	return cancel, done
}

func TestShutdownStopsStalledReconnect(t *testing.T) {
	for _, how := range []string{"signal", "close"} {
		t.Run(how, func(t *testing.T) {
			tb := newTestBot(t)
			cancel, done := stallReconnect(t, tb, silentScript)
			if how == "signal" {
				cancel()
			} else {
				go tb.Close(context.Background())
			}
			if err := waitRun(t, done, signalGrace+2*time.Second); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReconnectRetriesStalledHandshakeAndResumes(t *testing.T) {
	tb := newTestBot(t)
	tb.connectTimeout = 500 * time.Millisecond
	tb.newConnectBackoff = func() func() time.Duration { return func() time.Duration { return 0 } }
	resumed := make(chan struct{}, 1)
	cancel, done := stallReconnect(t, tb, func(c *websocket.Conn) {
		if c.WriteJSON(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}}) != nil {
			return
		}
		var frame struct {
			Op int
			D  struct {
				Session string `json:"session_id"`
				Seq     int
			}
		}
		if c.ReadJSON(&frame) != nil || frame.Op != 6 || frame.D.Session != "session" || frame.D.Seq != 1 {
			t.Error("expected RESUME for the previous session and sequence")
			return
		}
		if c.WriteJSON(map[string]any{"op": 0, "s": 2, "t": "RESUMED", "d": map[string]any{}}) != nil {
			return
		}
		resumed <- struct{}{}
		silentScript(c)
	})
	select {
	case <-resumed:
	case <-time.After(4 * time.Second):
		t.Fatal("gateway did not resume")
	}
	cancel()
	if err := waitRun(t, done, 4*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestReconnectFrameDuringHandshakeRetriesAndShutsDown(t *testing.T) {
	for _, stage := range []string{"before hello", "after identify"} {
		t.Run(stage, func(t *testing.T) {
			tb := newTestBot(t)
			tb.newConnectBackoff = func() func() time.Duration { return func() time.Duration { return 0 } }
			g := startFakeGateway(t, func(c *websocket.Conn) {
				if stage == "after identify" {
					if err := c.WriteJSON(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}}); err != nil {
						return
					}
					if _, _, err := c.ReadMessage(); err != nil {
						return
					}
				}
				if err := c.WriteJSON(map[string]any{"op": 7, "d": nil}); err != nil {
					return
				}
				silentScript(c)
			}, readyScript)
			tb.connectTo(g, nil)
			cancel, done := tb.runBot(t)
			defer cancel()
			waitFor(t, "READY after reconnect", func() bool { return tb.applicationID() == "5" })
			if got := g.connections.Load(); got != 2 {
				t.Fatalf("got %d connections", got)
			}
			cancel()
			if err := waitRun(t, done, 4*time.Second); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type stalledDiscovery struct {
	*fakeAPI
	started chan struct{}
}

func (s stalledDiscovery) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/gateway") {
		return s.fakeAPI.RoundTrip(r)
	}
	close(s.started)
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestShutdownCancelsGatewayDiscovery(t *testing.T) {
	tb := newTestBot(t)
	started := make(chan struct{})
	tb.Session.Client.Transport = stalledDiscovery{tb.api, started}
	cancel, done := tb.runBot(t)
	defer cancel()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway discovery did not start")
	}
	cancel()
	if err := waitRun(t, done, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}
