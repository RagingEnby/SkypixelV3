package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/logging/logtest"
)

// apiRequest is one REST call the bot made.
type apiRequest struct {
	Method string
	Path   string
	Body   []byte
}

func (r apiRequest) json(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(r.Body, &out); err != nil {
		t.Fatalf("%s %s body %q: %v", r.Method, r.Path, r.Body, err)
	}
	return out
}

// apiResponse is a canned REST answer.
type apiResponse struct {
	Status int
	Body   any // marshalled to JSON; a string is sent as is
}

// fakeAPI is Discord's REST API for a real discordgo session.
type fakeAPI struct {
	mu       sync.Mutex
	requests []apiRequest
	routes   map[string]func(apiRequest) apiResponse
	notify   chan apiRequest
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{routes: map[string]func(apiRequest) apiResponse{}, notify: make(chan apiRequest, 100)}
}

// on answers "METHOD /path" requests. The path has no /api/v10 prefix or
// query.
func (f *fakeAPI) on(route string, handler func(apiRequest) apiResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[route] = handler
}

func (f *fakeAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	path := strings.TrimPrefix(req.URL.Path, "/api/v"+discordgo.APIVersion)
	request := apiRequest{Method: req.Method, Path: path, Body: body}
	f.mu.Lock()
	f.requests = append(f.requests, request)
	handler := f.routes[req.Method+" "+path]
	f.mu.Unlock()
	select {
	case f.notify <- request:
	default:
	}
	response := apiResponse{Status: http.StatusOK, Body: map[string]any{"id": "1"}}
	switch {
	case handler != nil:
		response = handler(request)
	case req.Method == http.MethodDelete:
		response = apiResponse{Status: http.StatusNoContent}
	case req.Method == http.MethodPost && strings.HasSuffix(path, "/callback"):
		response = apiResponse{Status: http.StatusNoContent}
	}
	var payload []byte
	switch typed := response.Body.(type) {
	case nil:
	case string:
		payload = []byte(typed)
	default:
		payload, _ = json.Marshal(typed)
	}
	status := response.Status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(payload)),
		Request:    req,
	}, nil
}

func (f *fakeAPI) all() []apiRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiRequest(nil), f.requests...)
}

// find returns the requests for one route.
func (f *fakeAPI) find(method, path string) []apiRequest {
	var out []apiRequest
	for _, request := range f.all() {
		if request.Method == method && request.Path == path {
			out = append(out, request)
		}
	}
	return out
}

// wait returns the next request for the route, made within two seconds.
func (f *fakeAPI) wait(t *testing.T, method, path string) apiRequest {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if found := f.find(method, path); len(found) > 0 {
			return found[0]
		}
		select {
		case <-f.notify:
		case <-deadline:
			t.Fatalf("no %s %s; got %+v", method, path, f.all())
		}
	}
}

// lockedBuffer is a bytes.Buffer that goroutines can share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testBot is a bot on a fake API with a temp storage directory.
type testBot struct {
	*Bot
	api  *fakeAPI
	logs *logtest.Recorder
	// warnings is what the bot printed to stderr.
	warnings *lockedBuffer
}

func newTestBot(t *testing.T) *testBot {
	t.Helper()
	api := newFakeAPI()
	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: api}
	session.ShouldRetryOnRateLimit = false
	session.MaxRestRetries = 0
	logs, logger := logtest.New()
	warnings := &lockedBuffer{}
	b, err := New(context.Background(), Options{
		Settings: config.Settings{BotToken: "test-token", StorageDir: t.TempDir()},
		Logger:   logger,
		Session:  session,
		Warnings: warnings,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.readyDelay = 20 * time.Millisecond
	b.closeServices = func(context.Context) []error { return nil }
	t.Cleanup(func() { b.Close(context.Background()) })
	return &testBot{Bot: b, api: api, logs: logs, warnings: warnings}
}

// event feeds one gateway event to the bot as discordgo would.
func (tb *testBot) event(t *testing.T, kind string, raw string, parsed any) {
	t.Helper()
	tb.onEvent(tb.Session, &discordgo.Event{Type: kind, RawData: json.RawMessage(raw), Struct: parsed})
}

// interaction feeds an INTERACTION_CREATE from its JSON.
func (tb *testBot) interaction(t *testing.T, raw string) {
	t.Helper()
	var inter discordgo.InteractionCreate
	if err := json.Unmarshal([]byte(raw), &inter); err != nil {
		t.Fatal(err)
	}
	tb.event(t, "INTERACTION_CREATE", raw, &inter)
}

// waitFor waits up to two seconds for cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func hasMessage(logs *logtest.Recorder, level slog.Level, message string) bool {
	for _, line := range logs.Lines(level) {
		if line.Message == message {
			return true
		}
	}
	return false
}

// slashJSON is a slash command interaction from user 1 in server 9.
func slashJSON(name string, options string) string {
	return fmt.Sprintf(`{"id":"100","application_id":"5","type":2,"token":"tok","guild_id":"9",
		"member":{"user":{"id":"1","username":"user"}},
		"authorizing_integration_owners":{"0":"9"},
		"data":{"id":"50","name":%q,"type":1,"options":%s}}`, name, options)
}
