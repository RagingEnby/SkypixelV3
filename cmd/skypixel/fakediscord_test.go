package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/catalog"
)

// testToken is the fake bot token every startup test uses. No test sends a
// real token anywhere.
const testToken string = "fake-token"

// testItems is a two-item catalog, the shape of storage/items.json and of
// the item API's answer.
const testItems string = `{"items":[` +
	`{"id":"TEST_MEMENTO","name":"Test Memento","category":"MEMENTO","material":"PAPER"},` +
	`{"id":"TEST_HELMET","name":"Test Helmet","material":"LEATHER_HELMET","category":"HELMET","color":"1,2,3"}]}`

// loadTestItems fills the catalog from testItems instead of the network.
func loadTestItems(_ context.Context, services *bot.Services, _ string) error {
	items, err := catalog.ValidateItems([]byte(testItems))
	if err != nil {
		return err
	}
	return services.Catalog.Initialize(items)
}

// gatewayFrame is one payload the bot sent on the gateway.
type gatewayFrame struct {
	Op   int             `json:"op"`
	Data json.RawMessage `json:"d"`
}

// fakeDiscord is Discord's REST API and gateway, served locally. It answers
// a real discordgo session, either in process through transport and dialer
// or through a proxy in front of the built binary.
type fakeDiscord struct {
	// loginStatus answers GET /users/@me. 200 accepts the token.
	loginStatus int
	// sendReady makes the gateway send READY after IDENTIFY. Without it the
	// gateway sends RESUMED, so the bot connects but never becomes ready and
	// starts no trackers.
	sendReady bool
	// gatewayURL is what GET /gateway returns.
	gatewayURL string
	// gatewayAddress is startGateway's server, which in-process sessions
	// dial whatever gatewayURL says.
	gatewayAddress string
	// onClose runs when the bot sends a close frame, before the gateway
	// answers it.
	onClose func()

	mu         sync.Mutex
	requests   []string
	tokens     []string
	frames     []gatewayFrame
	closeCodes []int
	events     chan string
}

func newFakeDiscord(loginStatus int, sendReady bool) *fakeDiscord {
	return &fakeDiscord{
		loginStatus: loginStatus,
		sendReady:   sendReady,
		gatewayURL:  "ws://gateway.discord.test",
		events:      make(chan string, 100),
	}
}

func (f *fakeDiscord) event(name string) {
	select {
	case f.events <- name:
	default:
	}
}

// waitEvent waits for the named event, skipping others.
func (f *fakeDiscord) waitEvent(t *testing.T, name string) {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case got := <-f.events:
			if got == name {
				return
			}
		case <-timeout:
			t.Fatalf("no %s event; requests %v", name, f.Requests())
		}
	}
}

// Requests returns the REST calls as "METHOD /path", without the API
// version prefix.
func (f *fakeDiscord) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Tokens returns the Authorization header of each REST call.
func (f *fakeDiscord) Tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tokens)
}

// Frames returns the gateway payloads the bot sent.
func (f *fakeDiscord) Frames() []gatewayFrame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.frames)
}

// CloseCodes returns the close codes the bot sent on the gateway.
func (f *fakeDiscord) CloseCodes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.closeCodes)
}

// ServeHTTP answers the REST API.
func (f *fakeDiscord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v"+discordgo.APIVersion)
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+path)
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && path == "/users/@me":
		if f.loginStatus != http.StatusOK {
			w.WriteHeader(f.loginStatus)
			_, _ = io.WriteString(w, `{"message": "401: Unauthorized", "code": 0}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"42","username":"Skypixel","discriminator":"0","bot":true}`)
	case r.Method == http.MethodGet && path == "/gateway":
		_ = json.NewEncoder(w).Encode(map[string]string{"url": f.gatewayURL})
	case strings.HasPrefix(path, "/applications/") && strings.HasSuffix(path, "/commands"):
		if r.Method == http.MethodPut {
			_, _ = w.Write(body)
			return
		}
		_, _ = io.WriteString(w, "[]")
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message": "404: Not Found", "code": 0}`)
	}
}

// serveGateway is the gateway: HELLO, then IDENTIFY, then READY or a
// heartbeat ACK, then it records what the bot sends until it closes.
func (f *fakeDiscord) serveGateway(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetCloseHandler(func(code int, text string) error {
		f.mu.Lock()
		f.closeCodes = append(f.closeCodes, code)
		onClose := f.onClose
		f.mu.Unlock()
		if onClose != nil {
			onClose()
		}
		f.event("closed")
		return conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(time.Second))
	})
	if err := conn.WriteJSON(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 45000}}); err != nil {
		return
	}
	for {
		var frame gatewayFrame
		if err := conn.ReadJSON(&frame); err != nil {
			return
		}
		f.mu.Lock()
		f.frames = append(f.frames, frame)
		f.mu.Unlock()
		var reply any
		switch frame.Op {
		case 1:
			reply = map[string]any{"op": 11}
		case 2:
			f.event("identify")
			// discordgo's Open holds the session lock while it reads the
			// first packet after IDENTIFY, and a heartbeat ACK takes that
			// lock, so the packet that leaves the bot not ready is a
			// dispatch the bot ignores.
			reply = map[string]any{"op": 0, "t": "RESUMED", "s": 1, "d": map[string]any{}}
			if f.sendReady {
				reply = map[string]any{"op": 0, "t": "READY", "s": 1, "d": map[string]any{
					"v":          10,
					"user":       map[string]any{"id": "42", "username": "Skypixel", "discriminator": "0", "bot": true},
					"guilds":     []any{},
					"session_id": "session",
					"application": map[string]any{
						"id": "42", "flags": 0,
					},
				}}
			}
		case 3:
			f.event("presence")
		}
		if reply != nil {
			if err := conn.WriteJSON(reply); err != nil {
				return
			}
		}
	}
}

// handlerTransport sends requests to a handler in process.
type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

// startGateway serves the gateway on a local port for in-process sessions.
// Start it before taking the goroutine snapshot for checkNoLeaks.
func (f *fakeDiscord) startGateway(t *testing.T) {
	t.Helper()
	gateway := httptest.NewServer(http.HandlerFunc(f.serveGateway))
	t.Cleanup(gateway.Close)
	f.gatewayAddress = gateway.Listener.Addr().String()
}

// session returns a discordgo session whose REST calls reach f in process,
// and whose gateway connection reaches startGateway's server.
func (f *fakeDiscord) session(t *testing.T) *discordgo.Session {
	t.Helper()
	session, err := discordgo.New("Bot " + testToken)
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: handlerTransport{f}}
	address := f.gatewayAddress
	session.Dialer = &websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if address == "" {
				return nil, errNoNetwork
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
		HandshakeTimeout: 10 * time.Second,
	}
	return session
}

// closedPort returns a local TCP port that nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// subscriptionsPath is the repository's subscriptions file.
func subscriptionsPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "config", "subscriptions.toml"))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// liveEnv sets the startup variables for a run that reaches the Discord
// login: the fake token, a MongoDB URI on a closed port, a temporary
// storage folder, an item API on a closed port, and the repository's
// subscriptions.
func liveEnv(t *testing.T) string {
	t.Helper()
	storage := t.TempDir()
	clearEnv(t, map[string]string{
		"SKYPIXEL_BOT_TOKEN":     testToken,
		"SKYPIXEL_MONGODB_URI":   "mongodb://127.0.0.1:" + closedPort(t),
		"SKYPIXEL_STORAGE_DIR":   storage,
		"SKYPIXEL_API_URL":       "http://127.0.0.1:" + closedPort(t),
		"SKYPIXEL_SUBSCRIPTIONS": subscriptionsPath(t),
	})
	return storage
}

// restoreDiscordgoLogger puts back discordgo's package logger, which
// newBot replaces.
func restoreDiscordgoLogger(t *testing.T) {
	t.Helper()
	previous := discordgo.Logger
	t.Cleanup(func() { discordgo.Logger = previous })
}

// goroutines returns the running goroutines' stacks by goroutine id.
func goroutines() map[string]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := map[string]string{}
	for block := range strings.SplitSeq(string(buf), "\n\n") {
		header, _, _ := strings.Cut(block, " [")
		out[strings.TrimPrefix(header, "goroutine ")] = block
	}
	return out
}

// checkNoLeaks fails when goroutines that started after before still run.
// Goroutines that are stopping get a few seconds to finish. The os/signal
// loop is not a leak: the first signal.Notify starts it for the life of the
// process.
func checkNoLeaks(t *testing.T, before map[string]string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var leaked []string
		for id, stack := range goroutines() {
			if _, ok := before[id]; !ok && !strings.Contains(stack, "os/signal.signal_recv") {
				leaked = append(leaked, stack)
			}
		}
		if len(leaked) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines still run after shutdown:\n\n%s", len(leaked), strings.Join(leaked, "\n\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// readLog returns a log file in the storage folder.
func readLog(t *testing.T, storage, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(storage, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// noPanic fails when the output shows a panic or a data race.
func noPanic(t *testing.T, outputs ...string) {
	t.Helper()
	for _, output := range outputs {
		for _, sign := range []string{"panic:", "goroutine ", "DATA RACE"} {
			if strings.Contains(output, sign) {
				t.Fatalf("output has %q:\n%s", sign, output)
			}
		}
	}
}

var errNoNetwork = errors.New("no network in tests")
