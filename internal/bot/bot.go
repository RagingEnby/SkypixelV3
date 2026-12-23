// Package bot runs the Discord bot: the gateway session, application
// commands and their checks, component views, event hooks, tracker polling,
// and shutdown. It is the Go port of skypixel/app.py, services.py,
// checks.py, trackers/base.py, and commands/views.py, on top of discordgo
// instead of disnake.
package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/minecraft"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/outbox"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

// Intents are disnake's default intents plus members.
const Intents discordgo.Intent = 53575423

// ReadyDelay is how long the bot waits after the last startup server before
// it is ready, like disnake's guild_ready_timeout.
const ReadyDelay time.Duration = 2 * time.Second

// Logger names from the Python modules.
const (
	AppLoggerName           = "skypixel.app"
	SubscriptionsLoggerName = "skypixel.subscriptions"
)

// DatabaseFile is the state database in the storage directory.
const DatabaseFile string = "skypixel.db"

// Services holds the shared clients that commands and trackers use. It is
// the port of services.Services.
type Services struct {
	HTTP   *httpx.Client
	Mojang *mojang.Client
	// Mongo makes collections and upload queues that share one connection
	// pool per URI. Whoever makes a collection closes it.
	Mongo *mongostore.Clients
	// Items is the item database. Close closes it.
	Items     *mongostore.ItemRepository
	Minecraft *minecraft.Client
	// Catalog is loaded before the bot registers commands.
	Catalog *catalog.Catalog

	mu     sync.Mutex
	closed bool
}

// LoadCatalog loads the item catalog when there is one.
func (s *Services) LoadCatalog(ctx context.Context, storageDir string) error {
	if s.Catalog == nil {
		return nil
	}
	return s.Catalog.Load(ctx, storageDir)
}

// Close closes every client at once and returns the errors instead of
// stopping at the first. Later calls do nothing.
func (s *Services) Close(ctx context.Context) []error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	var closers []func(context.Context) error
	if s.Items != nil {
		closers = append(closers, s.Items.Close)
	}
	if s.Mojang != nil {
		closers = append(closers, s.Mojang.Close)
	}
	if s.HTTP != nil {
		closers = append(closers, func(context.Context) error {
			s.HTTP.Close()
			return nil
		})
	}
	return closeAll(ctx, closers)
}

// closeAll runs the closers at once, recovering panics, and returns their
// errors.
func closeAll(ctx context.Context, closers []func(context.Context) error) []error {
	errs := make([]error, len(closers))
	var wg sync.WaitGroup
	for i, closer := range closers {
		wg.Go(func() {
			errs[i] = func() (err error) {
				defer recoverError(&err)
				return closer(ctx)
			}()
		})
	}
	wg.Wait()
	return slices.DeleteFunc(errs, func(err error) bool { return err == nil })
}

// Options configure New.
type Options struct {
	Settings      config.Settings
	Subscriptions *subscriptions.Subscriptions
	Services      *Services
	// Logger is the bot's root logger, which writes skypixel.log.
	Logger *slog.Logger
	// DiscordLogger writes disnake.log.
	DiscordLogger *slog.Logger
	// Session replaces the discordgo session, for tests. Nil makes one from
	// the bot token.
	Session *discordgo.Session
	// Warnings receives disnake's command sync warnings, which Python's
	// warnings module printed to stderr instead of a log. Nil is os.Stderr.
	Warnings io.Writer
}

// ReadyHook runs each time the bot is ready.
type ReadyHook func(ctx context.Context) error

// Guilds looks up cached servers. *discordgo.State implements it.
type Guilds interface {
	Guild(guildID string) (*discordgo.Guild, error)
}

// GuildInfo snapshots the fields used by command and member logs.
// discordgo releases its read lock before returning a mutable guild.
func GuildInfo(cache Guilds, id string) (*discordgo.Guild, error) {
	guild, err := cache.Guild(id)
	if err != nil || guild == nil {
		return nil, err
	}
	if state, ok := cache.(*discordgo.State); ok {
		state.RLock()
		defer state.RUnlock()
	}
	return &discordgo.Guild{ID: guild.ID, Name: guild.Name, Icon: guild.Icon}, nil
}

// GuildHook runs when the bot joins or leaves a server.
type GuildHook func(ctx context.Context, guild *discordgo.Guild) error

// MemberHook runs when a member joins a cached server.
type MemberHook func(ctx context.Context, member *discordgo.Member) error

// MemberRemoveHook runs when a member leaves any server, like disnake's
// on_raw_member_remove.
type MemberRemoveHook func(ctx context.Context, event *discordgo.GuildMemberRemove) error

// MessageHook runs for each new message.
type MessageHook func(ctx context.Context, message *discordgo.Message) error

// InteractionHook runs for each button press, select, or modal submit, after
// the views got it.
type InteractionHook func(ctx context.Context, inter *Interaction) error

// namedCloser is a cog's close method.
type namedCloser struct {
	name  string
	close func(ctx context.Context) error
}

// Bot is the Discord bot. Its exported fields are the shared state that
// commands and trackers use.
type Bot struct {
	Session       *discordgo.Session
	DB            *store.DB
	Outbox        *outbox.Outbox
	BidEditor     *outbox.BidEditor
	Delivery      *delivery.Deliverer
	Services      *Services
	Settings      config.Settings
	Subscriptions *subscriptions.Subscriptions
	// Logger is the skypixel.app logger.
	Logger *slog.Logger

	root          *slog.Logger
	discordLogger *slog.Logger
	warnings      io.Writer

	// gateway tracks the first connection's dials so a stalled handshake
	// can be stopped.
	gateway        gatewayConns
	connectTimeout time.Duration
	// newConnectBackoff returns the wait before each retry of the first
	// connection. Tests replace it.
	newConnectBackoff func() func() time.Duration

	mu           sync.Mutex
	commands     map[commandKey]*Command
	commandOrder []commandKey
	checks       []CheckFunc
	commandHooks map[discordgo.ApplicationCommandType][]CommandHook
	errorHooks   map[discordgo.ApplicationCommandType][]CommandErrorHook
	readyHooks   []ReadyHook
	joinHooks    []GuildHook
	removeHooks  []GuildHook
	memberHooks  []MemberHook
	leaveHooks   []MemberRemoveHook
	messageHooks []MessageHook
	buttonHooks  []InteractionHook
	selectHooks  []InteractionHook
	modalHooks   []InteractionHook
	pollers      []*pollerRunner
	closers      []namedCloser

	views  *viewStore
	modals *modalStore

	syncMu         sync.Mutex
	syncing        atomic.Bool
	syncOnce       sync.Once
	commandCacheMu sync.Mutex
	remoteGlobal   []*discordgo.ApplicationCommand
	remoteGuildIDs map[int64]map[string]bool
	appID          atomic.Value

	readyUser  atomic.Value
	readyDelay time.Duration
	readyMu    sync.Mutex
	readyGen   int
	waiting    bool
	readyTimer *time.Timer

	outboxMu     sync.Mutex
	outboxCancel context.CancelFunc
	outboxDone   chan struct{}

	subscriptionsChecked atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc

	taskMu      sync.Mutex
	tasksClosed bool
	tasks       sync.WaitGroup

	closeMu     sync.Mutex
	stopGateway context.CancelFunc
	closed      atomic.Bool
	// closeServices closes the shared clients. Tests replace it.
	closeServices func(ctx context.Context) []error
}

// New builds the bot. It opens the state database, which imports the old
// JSON state files the first time, and adds the patron check. Register
// commands, pollers, and hooks before Run.
func New(ctx context.Context, opts Options) (*Bot, error) {
	root := opts.Logger
	if root == nil {
		root = slog.Default()
	}
	discordLogger := opts.DiscordLogger
	if discordLogger == nil {
		discordLogger = logging.Named(root, logging.DiscordName)
	}
	services := opts.Services
	if services == nil {
		services = &Services{}
	}
	session := opts.Session
	if session == nil {
		var err error
		session, err = discordgo.New("Bot " + opts.Settings.BotToken)
		if err != nil {
			return nil, fmt.Errorf("create the Discord session: %w", err)
		}
		// disnake.log records INFO and above.
		session.LogLevel = discordgo.LogInformational
	}
	session.Identify.Intents = Intents
	// The bot's own handler must see events in order. It starts a goroutine
	// for each hook, as disnake starts a task for each listener.
	session.SyncEvents = true
	session.ShouldReconnectOnError = false // Run bounds every handshake, including resumes.

	db, err := store.Open(ctx, filepath.Join(opts.Settings.StorageDir, DatabaseFile), opts.Settings.StorageDir, root)
	if err != nil {
		return nil, err
	}
	deliverer := delivery.New(delivery.SessionDiscord{Session: session}, opts.Settings.StorageDir, root)
	warnings := opts.Warnings
	if warnings == nil {
		warnings = os.Stderr
	}
	botCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b := &Bot{
		Session:        session,
		DB:             db,
		Outbox:         outbox.New(db, deliverer, root),
		BidEditor:      outbox.NewBidEditor(db, deliverer, services.Mojang, root),
		Delivery:       deliverer,
		Services:       services,
		Settings:       opts.Settings,
		Subscriptions:  opts.Subscriptions,
		Logger:         logging.Named(root, AppLoggerName),
		root:           root,
		discordLogger:  discordLogger,
		warnings:       warnings,
		connectTimeout: ConnectTimeout,
		newConnectBackoff: func() func() time.Duration {
			return newBackoff().delay
		},
		commands:       map[commandKey]*Command{},
		commandHooks:   map[discordgo.ApplicationCommandType][]CommandHook{},
		errorHooks:     map[discordgo.ApplicationCommandType][]CommandErrorHook{},
		remoteGuildIDs: map[int64]map[string]bool{},
		readyDelay:     ReadyDelay,
		ctx:            botCtx,
		cancel:         cancel,
	}
	b.appID.Store("")
	b.closeServices = services.Close
	b.views = newViewStore(b)
	b.modals = newModalStore(b)
	b.AddCheck(PatronCheck)
	session.AddHandler(b.onEvent)
	return b, nil
}

// Root returns the root logger, for packages that name their own logger.
func (b *Bot) Root() *slog.Logger { return b.root }

// DiscordLogger returns the logger that writes disnake.log.
func (b *Bot) DiscordLogger() *slog.Logger { return b.discordLogger }

// Context returns a context that ends when the bot closes.
func (b *Bot) Context() context.Context { return b.ctx }

// AddPoller registers a tracker. Its loop starts on the first ready event
// and stops when the bot closes.
func (b *Bot) AddPoller(poller Poller) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pollers = append(b.pollers, newPollerRunner(poller, b.Logger))
}

// AddCloser registers a cog's close function, which runs on shutdown at the
// same time as the pollers' closes.
func (b *Bot) AddCloser(name string, close func(ctx context.Context) error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closers = append(b.closers, namedCloser{name, close})
}

// OnReady adds a hook that runs each time the bot is ready.
func (b *Bot) OnReady(hook ReadyHook) {
	b.addHook(func() { b.readyHooks = append(b.readyHooks, hook) })
}

// OnGuildJoin adds a hook for joining a server.
func (b *Bot) OnGuildJoin(hook GuildHook) {
	b.addHook(func() { b.joinHooks = append(b.joinHooks, hook) })
}

// OnGuildRemove adds a hook for leaving a server.
func (b *Bot) OnGuildRemove(hook GuildHook) {
	b.addHook(func() { b.removeHooks = append(b.removeHooks, hook) })
}

// OnMemberJoin adds a hook for a member joining a cached server.
func (b *Bot) OnMemberJoin(hook MemberHook) {
	b.addHook(func() { b.memberHooks = append(b.memberHooks, hook) })
}

// OnRawMemberRemove adds a hook for a member leaving any server.
func (b *Bot) OnRawMemberRemove(hook MemberRemoveHook) {
	b.addHook(func() { b.leaveHooks = append(b.leaveHooks, hook) })
}

// OnMessage adds a hook for new messages, including the bot's own.
func (b *Bot) OnMessage(hook MessageHook) {
	b.addHook(func() { b.messageHooks = append(b.messageHooks, hook) })
}

// OnButtonClick adds a hook for every button press, like on_button_click.
func (b *Bot) OnButtonClick(hook InteractionHook) {
	b.addHook(func() { b.buttonHooks = append(b.buttonHooks, hook) })
}

// OnDropdown adds a hook for every select menu, like on_dropdown.
func (b *Bot) OnDropdown(hook InteractionHook) {
	b.addHook(func() { b.selectHooks = append(b.selectHooks, hook) })
}

// OnModalSubmit adds a hook for every modal submit.
func (b *Bot) OnModalSubmit(hook InteractionHook) {
	b.addHook(func() { b.modalHooks = append(b.modalHooks, hook) })
}

func (b *Bot) addHook(add func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	add()
}

func hooksOf[T any](b *Bot, list *[]T) []T {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(*list)
}

func (b *Bot) applicationID() string {
	id, _ := b.appID.Load().(string)
	return id
}

// goEvent runs fn in its own goroutine and logs its error the way
// SkypixelBot.on_error did. Nothing starts after Close.
func (b *Bot) goEvent(event string, fn func(ctx context.Context) error) {
	b.taskMu.Lock()
	if b.tasksClosed {
		b.taskMu.Unlock()
		return
	}
	b.tasks.Add(1)
	b.taskMu.Unlock()
	go func() {
		defer b.tasks.Done()
		err := func() (err error) {
			defer recoverError(&err)
			return fn(b.ctx)
		}()
		if err != nil && b.ctx.Err() == nil {
			b.Logger.Error(fmt.Sprintf("The %s event failed.", event), "error", err)
		}
	}()
}

// goTask runs fn like goEvent.
func (b *Bot) goTask(name string, fn func(ctx context.Context) error) {
	b.goEvent(name, fn)
}

// PanicError is a recovered panic from a handler, hook, or worker
// goroutine. It is safego.PanicError, so the error formatters that look for
// it also catch panics recovered outside this package.
type PanicError = safego.PanicError

// recoverError turns a panic into an error, as Python turned any exception
// into a logged failure.
func recoverError(err *error) {
	if value := recover(); value != nil {
		*err = &PanicError{Value: value, Stack: debug.Stack()}
	}
}

func isHTTPError(err error) bool {
	var restErr *discordgo.RESTError
	return errors.As(err, &restErr)
}

// onEvent handles every gateway event in order. It must not block, so it
// starts goroutines for anything slow.
func (b *Bot) onEvent(_ *discordgo.Session, event *discordgo.Event) {
	if b.closed.Load() {
		return
	}
	switch event.Type {
	case "READY":
		if ready, ok := event.Struct.(*discordgo.Ready); ok {
			b.handleReady(ready)
		}
	case "GUILD_CREATE":
		if create, ok := event.Struct.(*discordgo.GuildCreate); ok {
			b.handleGuildCreate(create.Guild, event.RawData)
		}
	case "GUILD_DELETE":
		if remove, ok := event.Struct.(*discordgo.GuildDelete); ok {
			b.handleGuildDelete(remove, event.RawData)
		}
	case "GUILD_MEMBER_ADD":
		if add, ok := event.Struct.(*discordgo.GuildMemberAdd); ok && add.Member != nil {
			b.handleMemberAdd(add.Member)
		}
	case "GUILD_MEMBER_REMOVE":
		if remove, ok := event.Struct.(*discordgo.GuildMemberRemove); ok {
			for _, hook := range hooksOf(b, &b.leaveHooks) {
				b.goEvent("on_raw_member_remove", func(ctx context.Context) error { return hook(ctx, remove) })
			}
		}
	case "MESSAGE_CREATE":
		if create, ok := event.Struct.(*discordgo.MessageCreate); ok && create.Message != nil {
			for _, hook := range hooksOf(b, &b.messageHooks) {
				b.goEvent("on_message", func(ctx context.Context) error { return hook(ctx, create.Message) })
			}
		}
	case "INTERACTION_CREATE":
		if create, ok := event.Struct.(*discordgo.InteractionCreate); ok && create.Interaction != nil {
			b.handleInteraction(create.Interaction, event.RawData)
		}
	}
}

func (b *Bot) handleReady(ready *discordgo.Ready) {
	if ready.Application != nil && ready.Application.ID != "" {
		b.appID.Store(ready.Application.ID)
	} else if ready.User != nil {
		b.appID.Store(ready.User.ID)
	}
	user := ""
	if ready.User != nil {
		// discordgo prints a migrated name without "#0", as disnake did.
		user = ready.User.String()
	}
	b.readyUser.Store(user)
	b.readyMu.Lock()
	b.readyGen++
	b.waiting = true
	gen := b.readyGen
	if b.readyTimer != nil {
		b.readyTimer.Stop()
	}
	b.readyTimer = time.AfterFunc(b.readyDelay, func() { b.finishReady(gen) })
	b.readyMu.Unlock()
	// disnake synced once, after the first connection.
	b.syncOnce.Do(func() {
		b.goTask("command sync", func(ctx context.Context) error {
			b.SyncCommands(ctx)
			return nil
		})
	})
}

// finishReady dispatches the ready event once no server arrived for
// ReadyDelay.
func (b *Bot) finishReady(gen int) {
	b.readyMu.Lock()
	if gen != b.readyGen || !b.waiting {
		b.readyMu.Unlock()
		return
	}
	b.waiting = false
	b.readyTimer = nil
	b.readyMu.Unlock()
	b.dispatchReady()
}

func (b *Bot) dispatchReady() {
	if b.closed.Load() {
		return
	}
	user, _ := b.readyUser.Load().(string)
	b.Logger.Info(fmt.Sprintf("Logged in as %s.", user))
	b.startOutbox()
	if b.subscriptionsChecked.CompareAndSwap(false, true) && b.Subscriptions != nil {
		subscriptions.CheckChannels(subscriptions.StateCache{State: b.Session.State}, b.Subscriptions, logging.Named(b.root, SubscriptionsLoggerName))
	}
	b.mu.Lock()
	pollers := slices.Clone(b.pollers)
	b.mu.Unlock()
	for _, runner := range pollers {
		runner.start(b.ctx)
	}
	for _, hook := range hooksOf(b, &b.readyHooks) {
		b.goEvent("on_ready", hook)
	}
}

// startOutbox starts the alert sender and the bid editor unless they are
// running or the bot is closed.
func (b *Bot) startOutbox() {
	b.outboxMu.Lock()
	defer b.outboxMu.Unlock()
	if b.closed.Load() {
		return
	}
	if b.outboxDone != nil {
		select {
		case <-b.outboxDone:
		default:
			return
		}
	}
	ctx, cancel := context.WithCancel(b.ctx)
	done := make(chan struct{})
	b.outboxCancel, b.outboxDone = cancel, done
	go func() {
		defer close(done)
		var editor sync.WaitGroup
		editor.Go(func() { b.BidEditor.Run(ctx) })
		b.Outbox.Run(ctx)
		editor.Wait()
	}()
}

type availability struct {
	Unavailable *bool `json:"unavailable"`
}

func (b *Bot) handleGuildCreate(guild *discordgo.Guild, raw json.RawMessage) {
	var state availability
	_ = json.Unmarshal(raw, &state)
	if state.Unavailable != nil && *state.Unavailable {
		// Joined a server the bot cannot see yet.
		return
	}
	b.readyMu.Lock()
	if b.waiting {
		// Startup servers do not count as joins. Each one restarts the wait.
		if b.readyTimer != nil {
			b.readyTimer.Stop()
		}
		gen := b.readyGen
		b.readyTimer = time.AfterFunc(b.readyDelay, func() { b.finishReady(gen) })
		b.readyMu.Unlock()
		return
	}
	b.readyMu.Unlock()
	if state.Unavailable != nil {
		// A server came back from an outage.
		return
	}
	if guild == nil {
		return
	}
	// Snapshot the event before the next synchronous gateway update can
	// replace this guild. The hook only reads scalars and len(Members).
	snapshot := *guild
	for _, hook := range hooksOf(b, &b.joinHooks) {
		b.goEvent("on_guild_join", func(ctx context.Context) error { return hook(ctx, &snapshot) })
	}
}

func (b *Bot) handleGuildDelete(remove *discordgo.GuildDelete, raw json.RawMessage) {
	var state availability
	_ = json.Unmarshal(raw, &state)
	if remove.BeforeDelete == nil {
		id := ""
		if remove.Guild != nil {
			id = remove.Guild.ID
		}
		b.discordLogger.Debug(fmt.Sprintf("GUILD_DELETE referencing an unknown guild ID: %s. Discarding.", id))
		return
	}
	if state.Unavailable != nil && *state.Unavailable {
		// The server has an outage. The bot did not leave it.
		return
	}
	guild := remove.BeforeDelete
	for _, hook := range hooksOf(b, &b.removeHooks) {
		b.goEvent("on_guild_remove", func(ctx context.Context) error { return hook(ctx, guild) })
	}
}

func (b *Bot) handleMemberAdd(member *discordgo.Member) {
	if _, err := b.Session.State.Guild(member.GuildID); err != nil {
		b.discordLogger.Debug(fmt.Sprintf("GUILD_MEMBER_ADD referencing an unknown guild ID: %s. Discarding.", member.GuildID))
		return
	}
	snapshot := *member
	for _, hook := range hooksOf(b, &b.memberHooks) {
		b.goEvent("on_member_join", func(ctx context.Context) error { return hook(ctx, &snapshot) })
	}
}

type commandGuild struct {
	Data struct {
		GuildID string `json:"guild_id"`
	} `json:"data"`
}

func (b *Bot) handleInteraction(raw *discordgo.Interaction, data json.RawMessage) {
	inter := newInteraction(b, raw)
	switch raw.Type {
	case discordgo.InteractionApplicationCommand:
		var guild commandGuild
		_ = json.Unmarshal(data, &guild)
		inter.commandGuildID = guild.Data.GuildID
		b.goEvent("on_application_command", func(ctx context.Context) error { return b.processCommand(ctx, inter) })
	case discordgo.InteractionApplicationCommandAutocomplete:
		b.goEvent("on_application_command_autocomplete", func(ctx context.Context) error { return b.processAutocomplete(ctx, inter) })
	case discordgo.InteractionMessageComponent:
		b.views.dispatch(inter)
		event, hooks := "on_dropdown", hooksOf(b, &b.selectHooks)
		if inter.MessageComponentData().ComponentType == discordgo.ButtonComponent {
			event, hooks = "on_button_click", hooksOf(b, &b.buttonHooks)
		}
		for _, hook := range hooks {
			b.goEvent(event, func(ctx context.Context) error { return hook(ctx, inter) })
		}
	case discordgo.InteractionModalSubmit:
		b.modals.dispatch(inter)
		for _, hook := range hooksOf(b, &b.modalHooks) {
			b.goEvent("on_modal_submit", func(ctx context.Context) error { return hook(ctx, inter) })
		}
	}
}

// LoginError is disnake's LoginFailure: Discord rejected the token.
type LoginError struct {
	Err error
}

func (e *LoginError) Error() string { return "Improper token has been passed." }

func (e *LoginError) Unwrap() error { return e.Err }

// Login checks the token the way disnake's login did, by fetching the bot
// user.
func (b *Bot) Login(ctx context.Context) error {
	_, err := b.Session.User("@me", discordgo.WithContext(ctx))
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Response != nil && restErr.Response.StatusCode == http.StatusUnauthorized {
		return &LoginError{Err: err}
	}
	return err
}

// Run logs in, connects, and serves until ctx ends, then closes the bot.
func (b *Bot) Run(ctx context.Context) error {
	b.closeMu.Lock()
	if b.closed.Load() {
		b.closeMu.Unlock()
		return nil
	}
	ctx, stop := context.WithCancel(ctx)
	b.stopGateway = stop
	b.closeMu.Unlock()
	defer b.Close(context.WithoutCancel(ctx))
	defer stop()

	// disnake queued the command sync at login and held its lock from then
	// until the sync ended, so no guild command looks unknown before the
	// sync has cached what Discord has.
	b.syncing.Store(true)
	if err := b.Login(ctx); err != nil {
		return err
	}
	if b.Session.Dialer != nil {
		b.Session.Dialer = b.gateway.wrap(b.Session.Dialer)
	}
	return b.serveGateway(ctx)
}

// Close shuts the bot down in the Python order: cog closes and pollers at
// once, then the alert sender, then the shared clients, then the Discord
// session. Errors are logged, not returned. Later calls do nothing.
func (b *Bot) Close(ctx context.Context) {
	b.closeMu.Lock()
	defer b.closeMu.Unlock()
	if b.closed.Swap(true) {
		return
	}
	if b.stopGateway != nil {
		b.stopGateway()
	}
	b.mu.Lock()
	var closers []func(context.Context) error
	for _, runner := range b.pollers {
		closers = append(closers, runner.close)
	}
	for _, closer := range b.closers {
		closers = append(closers, closer.close)
	}
	b.mu.Unlock()
	for _, err := range closeAll(ctx, closers) {
		b.Logger.Error("A cog failed to close.", "error", err)
	}

	b.outboxMu.Lock()
	cancel, done := b.outboxCancel, b.outboxDone
	b.outboxMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}

	for _, err := range b.closeServices(ctx) {
		b.Logger.Error("A client failed to close.", "error", err)
	}

	b.readyMu.Lock()
	if b.readyTimer != nil {
		b.readyTimer.Stop()
	}
	b.readyMu.Unlock()
	if err := b.Session.Close(); err != nil && !errors.Is(err, discordgo.ErrWSNotFound) {
		b.discordLogger.Warn("Cannot close the Discord session.", "error", err)
	}
	b.views.stopAll()
	b.modals.stopAll()
	b.cancel()
	b.taskMu.Lock()
	b.tasksClosed = true
	b.taskMu.Unlock()
	b.tasks.Wait()
	if err := b.DB.Close(); err != nil {
		b.Logger.Error("Cannot close the state database.", "error", err)
	}
	b.Logger.Info("The bot has shut down.")
}

// IsClosed reports whether Close ran.
func (b *Bot) IsClosed() bool { return b.closed.Load() }

// GuildIDs returns the ids of the cached servers.
func (b *Bot) GuildIDs() []int64 {
	b.Session.State.RLock()
	defer b.Session.State.RUnlock()
	ids := make([]int64, 0, len(b.Session.State.Guilds))
	for _, guild := range b.Session.State.Guilds {
		if id, err := strconv.ParseInt(guild.ID, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// SetActivity shows text as the bot's custom status and sets it online, as
// disnake's change_presence(status=online, activity=CustomActivity(name=text))
// did. While the gateway is reconnecting it returns discordgo.ErrWSNotFound,
// and the status tracker logs "Skipping status update while the Discord
// gateway is reconnecting.".
func (b *Bot) SetActivity(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.Session.UpdateStatusComplex(activityStatus(text))
}

// activityStatus is disnake's presence payload for a custom status.
func activityStatus(text string) discordgo.UpdateStatusData {
	return discordgo.UpdateStatusData{
		Status: string(discordgo.StatusOnline),
		Activities: []*discordgo.Activity{{
			Name:  "Custom Status",
			Type:  discordgo.ActivityTypeCustom,
			State: text,
		}},
	}
}
