package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/storagelock"
)

// settingsVariables are every variable config.Load and subscriptions.Load
// read.
var settingsVariables = []string{
	"SKYPIXEL_BOT_TOKEN", "SKYPIXEL_MONGODB_URI", "SKYPIXEL_STORAGE_DIR",
	"SKYPIXEL_API_URL", "SKYPIXEL_SUBSCRIPTIONS",
}

// clearEnv unsets the settings variables for the test, like Python's
// patch.dict(os.environ, ..., clear=True), then sets values.
func clearEnv(t *testing.T, values map[string]string) {
	t.Helper()
	for _, name := range settingsVariables {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range values {
		t.Setenv(name, value)
	}
}

// startupEnv sets fixture credentials, a temporary storage folder, and the
// repository's subscriptions file.
func startupEnv(t *testing.T) string {
	t.Helper()
	storage := t.TempDir()
	clearEnv(t, map[string]string{
		"SKYPIXEL_BOT_TOKEN":     "token",
		"SKYPIXEL_MONGODB_URI":   "mongodb://localhost:27017",
		"SKYPIXEL_STORAGE_DIR":   storage,
		"SKYPIXEL_SUBSCRIPTIONS": filepath.Join("..", "..", "config", "subscriptions.toml"),
	})
	return storage
}

type fakeRunner struct {
	ran  int
	opts bot.Options
	run  func(ctx context.Context, opts bot.Options) error
}

func (r *fakeRunner) Run(ctx context.Context) error {
	r.ran++
	if r.run != nil {
		return r.run(ctx, r.opts)
	}
	return nil
}

// testStartup records the order of the startup steps and keeps the services
// it made.
type testStartup struct {
	startup
	mu       sync.Mutex
	events   []string
	services *bot.Services
	runner   *fakeRunner
}

func newTestStartup() *testStartup {
	s := &testStartup{runner: &fakeRunner{}}
	s.console = io.Discard
	s.newServices = func(settings config.Settings, logger *slog.Logger) *bot.Services {
		s.services = newServices(settings, logger)
		return s.services
	}
	s.loadCatalog = func(context.Context, *bot.Services, string) error {
		s.record("items")
		return nil
	}
	s.newBot = func(_ context.Context, opts bot.Options) (runner, error) {
		s.record("commands")
		s.runner.opts = opts
		return s.runner, nil
	}
	return s
}

func (s *testStartup) record(event string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

// httpClosed reports whether the services' HTTP client was closed. Do checks
// for a closed client first, and the cancelled context stops an open one
// before it sends or retries anything.
func httpClosed(t *testing.T, services *bot.Services) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := services.HTTP.Get(ctx, "http://127.0.0.1:1/")
	return errors.Is(err, httpx.ErrClosed)
}

func TestStartupLoadsItemsBeforeRegisteringCommands(t *testing.T) {
	storage := startupEnv(t)
	s := newTestStartup()
	if err := run(context.Background(), s.startup); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.events, []string{"items", "commands"}) {
		t.Fatalf("events %v", s.events)
	}
	if s.runner.ran != 1 || s.runner.opts.Settings.BotToken != "token" || s.runner.opts.Settings.StorageDir != storage {
		t.Fatalf("ran %d with %+v", s.runner.ran, s.runner.opts.Settings)
	}
	if s.runner.opts.Subscriptions == nil || s.runner.opts.Services != s.services ||
		s.runner.opts.Logger == nil || s.runner.opts.DiscordLogger == nil {
		t.Fatalf("options %+v", s.runner.opts)
	}
	services := s.services
	if services.HTTP == nil || services.Mojang == nil || services.Mongo == nil ||
		services.Items == nil || services.Minecraft == nil || services.Catalog == nil {
		t.Fatalf("services %+v", services)
	}
	// The bot owns the clients once it runs, so run leaves them open.
	if httpClosed(t, services) {
		t.Fatal("run closed the clients the bot owns")
	}
	for _, name := range []string{"skypixel.log", "disnake.log"} {
		if _, err := os.Stat(filepath.Join(storage, name)); err != nil {
			t.Fatal(err)
		}
	}
	services.Close(context.Background())
}

func TestStartupFailureClosesTheHTTPClient(t *testing.T) {
	startupEnv(t)
	s := newTestStartup()
	bad := errors.New("bad catalog")
	s.loadCatalog = func(context.Context, *bot.Services, string) error { return bad }
	if err := run(context.Background(), s.startup); !errors.Is(err, bad) {
		t.Fatalf("error %v", err)
	}
	if !httpClosed(t, s.services) || len(s.events) != 0 {
		t.Fatalf("closed %v, events %v", httpClosed(t, s.services), s.events)
	}
}

func TestBotSetupFailureClosesTheClients(t *testing.T) {
	startupEnv(t)
	s := newTestStartup()
	bad := errors.New("cannot open skypixel.db")
	s.newBot = func(context.Context, bot.Options) (runner, error) { return nil, bad }
	if err := run(context.Background(), s.startup); !errors.Is(err, bad) || !httpClosed(t, s.services) {
		t.Fatalf("error %v", err)
	}
}

func TestSettingsErrorsStopStartupWithTheirMessage(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "missing credentials",
			want: "Set the required credentials in the environment or .env: SKYPIXEL_BOT_TOKEN, SKYPIXEL_MONGODB_URI",
		},
		{
			name: "missing subscriptions",
			env: map[string]string{
				"SKYPIXEL_BOT_TOKEN": "token", "SKYPIXEL_MONGODB_URI": "uri",
				"SKYPIXEL_SUBSCRIPTIONS": "missing.toml",
			},
			want: "The subscriptions file missing.toml does not exist. Set SKYPIXEL_SUBSCRIPTIONS to its path.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			storage := filepath.Join(t.TempDir(), "storage")
			clearEnv(t, test.env)
			t.Setenv("SKYPIXEL_STORAGE_DIR", storage)
			s := newTestStartup()
			err := run(context.Background(), s.startup)
			var settingsErr *config.Error
			if !errors.As(err, &settingsErr) || err.Error() != test.want {
				t.Fatalf("error %v", err)
			}
			// Nothing starts before the settings are valid.
			if s.services != nil || len(s.events) != 0 {
				t.Fatal("startup went on")
			}
			if _, err := os.Stat(storage); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("logging started")
			}
		})
	}
}

// A second bot on the same storage folder stops before it logs, loads the
// catalog, or opens the database, and the first bot's lock ends with run.
func TestStartupStopsWhenAnotherBotHoldsTheStorageFolder(t *testing.T) {
	storage := filepath.Join(startupEnv(t), "storage")
	t.Setenv("SKYPIXEL_STORAGE_DIR", storage)
	held, err := storagelock.Acquire(storage)
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStartup()
	err = run(context.Background(), s.startup)
	want := "Another Skypixel bot is already using the storage folder " + storage + ". Stop it before you start this one."
	if !errors.Is(err, storagelock.ErrInUse) || err.Error() != want {
		t.Fatalf("error %v", err)
	}
	if s.services != nil || len(s.events) != 0 {
		t.Fatal("startup went on")
	}
	entries, err := os.ReadDir(storage)
	if err != nil || len(entries) != 1 || entries[0].Name() != storagelock.FileName {
		t.Fatalf("storage folder %v, %v", entries, err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	// A bot holds the lock while it runs and lets it go when run returns.
	s = newTestStartup()
	s.runner.run = func(context.Context, bot.Options) error {
		if _, err := storagelock.Acquire(storage); !errors.Is(err, storagelock.ErrInUse) {
			t.Errorf("lock while running: %v", err)
		}
		return nil
	}
	if err := run(context.Background(), s.startup); err != nil {
		t.Fatal(err)
	}
	s.services.Close(context.Background())
	after, err := storagelock.Acquire(storage)
	if err != nil {
		t.Fatalf("lock after run: %v", err)
	}
	if err := after.Close(); err != nil {
		t.Fatal(err)
	}
}

// recordingInbox is an error inbox whose handler keeps every message.
type recordingInbox struct {
	app, root string
	secrets   []string
	mu        sync.Mutex
	messages  []string
}

func (i *recordingInbox) Install(app, root string, secrets []string) (slog.Handler, error) {
	i.app, i.root, i.secrets = app, root, secrets
	return inboxHandler{i}, nil
}

type inboxHandler struct{ inbox *recordingInbox }

func (h inboxHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h inboxHandler) Handle(_ context.Context, record slog.Record) error {
	h.inbox.mu.Lock()
	defer h.inbox.mu.Unlock()
	h.inbox.messages = append(h.inbox.messages, record.Message)
	return nil
}
func (h inboxHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h inboxHandler) WithGroup(string) slog.Handler      { return h }

func TestTheErrorInboxSeesBothLoggers(t *testing.T) {
	startupEnv(t)
	inbox := &recordingInbox{}
	s := newTestStartup()
	s.errorInbox = inbox
	s.runner.run = func(_ context.Context, opts bot.Options) error {
		opts.Logger.Error("The ready event failed.")
		opts.DiscordLogger.Warn("Shard ID None heartbeat blocked for more than 10 seconds.")
		return nil
	}
	if err := run(context.Background(), s.startup); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if inbox.app != "skypixel" || inbox.root != wd || !slices.Equal(inbox.secrets, []string{"token", "mongodb://localhost:27017"}) {
		t.Fatalf("installed with %q %q %v", inbox.app, inbox.root, inbox.secrets)
	}
	if !slices.Contains(inbox.messages, "The ready event failed.") ||
		!slices.Contains(inbox.messages, "Shard ID None heartbeat blocked for more than 10 seconds.") {
		t.Fatalf("messages %v", inbox.messages)
	}
	s.services.Close(context.Background())
}

func TestNoErrorInboxWithoutTheHostFile(t *testing.T) {
	if hostErrorInbox() != nil {
		t.Fatal("an error inbox without the errorinbox build tag")
	}
	var _ logging.ErrorInbox = &recordingInbox{}
}

// The settings tests below are ports of SettingsTests in tests/test_app.py.
// They test internal/config through the startup that uses it.

func TestSettingsLoadFromTheEnvironment(t *testing.T) {
	clearEnv(t, map[string]string{
		"SKYPIXEL_BOT_TOKEN":   "new-token",
		"SKYPIXEL_MONGODB_URI": "new-uri",
		"SKYPIXEL_STORAGE_DIR": "custom",
	})
	loaded := config.Load()
	if err := loaded.Validate(); err != nil {
		t.Fatal(err)
	}
	if loaded.BotToken != "new-token" || loaded.MongoDBURI != "new-uri" || loaded.StorageDir != "custom" {
		t.Fatalf("settings %q %q %q", loaded.BotToken, loaded.MongoDBURI, loaded.StorageDir)
	}
	if loaded.APIURL != config.DefaultAPIURL {
		t.Fatalf("api url %q", loaded.APIURL)
	}
}

func TestEnvFileFillsUnsetVariablesWithoutOverridingSetOnes(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envFile, []byte("SKYPIXEL_BOT_TOKEN=file-token\nSKYPIXEL_MONGODB_URI=file-uri\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	clearEnv(t, map[string]string{"SKYPIXEL_BOT_TOKEN": "shell-token"})
	// The file sets a variable that t.Setenv did not register, so restore it.
	t.Cleanup(func() { os.Unsetenv("SKYPIXEL_MONGODB_URI") })
	if err := config.LoadEnvFile(envFile); err != nil {
		t.Fatal(err)
	}
	loaded := config.Load()
	if loaded.BotToken != "shell-token" || loaded.MongoDBURI != "file-uri" {
		t.Fatalf("settings %q %q", loaded.BotToken, loaded.MongoDBURI)
	}
}

func TestMissingEnvFileIsNotAnError(t *testing.T) {
	clearEnv(t, nil)
	if err := config.LoadEnvFile(filepath.Join(t.TempDir(), ".env")); err != nil {
		t.Fatal(err)
	}
	if _, ok := os.LookupEnv("SKYPIXEL_BOT_TOKEN"); ok {
		t.Fatal("token set")
	}
}

func TestMissingCredentialsGetAConfigurationError(t *testing.T) {
	err := config.Settings{}.Validate()
	var settingsErr *config.Error
	if !errors.As(err, &settingsErr) ||
		!strings.Contains(err.Error(), "SKYPIXEL_BOT_TOKEN") || !strings.Contains(err.Error(), "SKYPIXEL_MONGODB_URI") {
		t.Fatalf("error %v", err)
	}
}

func TestAPIURLLoadsFromTheEnvironmentAndIsValidated(t *testing.T) {
	clearEnv(t, map[string]string{"SKYPIXEL_API_URL": "http://api.local:9000/"})
	if got := config.Load().APIURL; got != "http://api.local:9000" {
		t.Fatalf("api url %q", got)
	}
	err := config.Settings{BotToken: "token", MongoDBURI: "uri", APIURL: "api.local"}.Validate()
	var settingsErr *config.Error
	if !errors.As(err, &settingsErr) {
		t.Fatalf("error %v", err)
	}
}
