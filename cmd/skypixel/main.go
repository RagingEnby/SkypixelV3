// Command skypixel runs the Skypixel Discord bot. It is the port of main.py,
// skypixel/__main__.py, and the startup half of skypixel/app.py.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/config"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/minecraft"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/storagelock"
	"github.com/RagingEnby/SkypixelV3/internal/subscriptions"
)

// appName names the bot to the error inbox.
const appName string = "skypixel"

func main() {
	if err := config.LoadEnvFile(config.EnvFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := serve(defaultStartup()); err != nil {
		// Settings errors are full sentences for the operator, as Python's
		// SystemExit(str(error)) printed them. Other errors print the same way
		// instead of a traceback.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// serve runs the bot until SIGINT or SIGTERM. The signal closes the bot as
// app.run's signal handlers did: cogs and trackers, the alert sender, the
// shared clients, then the Discord session. A second signal during shutdown
// is ignored, as Python's stop() ignored it.
func serve(s startup) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, s)
}

// runner is the part of *bot.Bot that run uses.
type runner interface {
	Run(ctx context.Context) error
}

// startup holds the steps of run that tests replace.
type startup struct {
	// console receives INFO and above. Nil is stdout.
	console io.Writer
	// errorInbox is the optional host-local error reporting hook.
	errorInbox  logging.ErrorInbox
	newServices func(settings config.Settings, logger *slog.Logger) *bot.Services
	loadCatalog func(ctx context.Context, services *bot.Services, storageDir string) error
	newBot      func(ctx context.Context, opts bot.Options) (runner, error)
}

func defaultStartup() startup {
	return startup{
		errorInbox:  hostErrorInbox(),
		newServices: newServices,
		loadCatalog: func(ctx context.Context, services *bot.Services, storageDir string) error {
			return services.LoadCatalog(ctx, storageDir)
		},
		newBot: newBot,
	}
}

// run loads the settings and subscriptions, locks the storage folder, sets
// up logging, loads the item catalog, then runs the bot until ctx ends. Any
// failure after the clients exist closes them.
func run(ctx context.Context, s startup) error {
	settings := config.Load()
	if err := settings.Validate(); err != nil {
		return err
	}
	subs, err := subscriptions.Load("")
	if err != nil {
		return err
	}
	// Only one bot, Go or Python, may use a storage folder at a time. The
	// lock comes before the logs, the database, and the item cache touch the
	// folder, and it lasts until run returns.
	lock, err := storagelock.Acquire(settings.StorageDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	secrets := []string{settings.BotToken, settings.MongoDBURI}
	options := logging.Options{Secrets: secrets, Console: s.console}
	if s.errorInbox != nil {
		root, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("find the project folder for the error inbox: %w", err)
		}
		handler, err := s.errorInbox.Install(appName, root, secrets)
		if err != nil {
			return fmt.Errorf("install the error inbox: %w", err)
		}
		options.Extra = append(options.Extra, handler)
	}
	logs, err := logging.Configure(settings.StorageDir, options)
	if err != nil {
		return err
	}
	defer logs.Close()
	logger := logs.Bot

	services := s.newServices(settings, logger)
	closeServices := func() {
		for _, err := range services.Close(context.WithoutCancel(ctx)) {
			logging.Named(logger, bot.AppLoggerName).Error("A client failed to close.", "error", err)
		}
	}
	// Commands read the catalog when they register, so it loads first.
	if err := s.loadCatalog(ctx, services, settings.StorageDir); err != nil {
		closeServices()
		return err
	}
	b, err := s.newBot(ctx, bot.Options{
		Settings:      settings,
		Subscriptions: subs,
		Services:      services,
		Logger:        logger,
		DiscordLogger: logs.Discord,
	})
	if err != nil {
		closeServices()
		return err
	}
	// Run closes the bot, and the bot closes the services.
	return b.Run(ctx)
}

// newServices builds the shared clients, as services.Services did.
func newServices(settings config.Settings, logger *slog.Logger) *bot.Services {
	client := httpx.New(settings.APIURL, logger)
	mongo := mongostore.NewClients(logger)
	return &bot.Services{
		HTTP:      client,
		Mojang:    mojang.New(client),
		Mongo:     mongo,
		Items:     mongo.ItemRepository(settings.MongoDBURI),
		Minecraft: minecraft.New(logger),
		Catalog:   catalog.New(client, logger),
	}
}

// newBot makes the bot and registers its features, as create_bot did.
func newBot(ctx context.Context, opts bot.Options) (runner, error) {
	discordgo.Logger = logging.DiscordgoLogger(opts.DiscordLogger)
	b, err := bot.New(ctx, opts)
	if err != nil {
		return nil, err
	}
	if _, err := register(ctx, b); err != nil {
		b.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return b, nil
}
