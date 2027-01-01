package main

import (
	"context"
	"errors"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/commands/guild"
	"github.com/RagingEnby/SkypixelV3/internal/commands/itemdb"
	"github.com/RagingEnby/SkypixelV3/internal/commands/logger"
	"github.com/RagingEnby/SkypixelV3/internal/commands/owner"
	"github.com/RagingEnby/SkypixelV3/internal/commands/rankviews"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/alpha"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/auctionhouse"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/firesale"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/job"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/motd"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/ranktracker"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/status"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/version"
	"github.com/RagingEnby/SkypixelV3/internal/trackers/zone"
	"github.com/RagingEnby/SkypixelV3/internal/uploadspool"
)

// cog is one entry of app.load_cogs: the Python cog class and the function
// that adds its Go port to the bot.
type cog struct {
	name string
	add  func(ctx context.Context, w *wiring) error
}

// cogs returns the features in the order of app.load_cogs.
func cogs() []cog {
	return []cog{
		{"AlphaTrackerCog", addAlpha},
		{"AuctionTrackerCog", addAuction},
		{"FireSaleTrackerCog", addFireSale},
		{"GuildCog", addGuild},
		{"ItemDBCog", addItemDB},
		{"LoggerCog", addLogger},
		{"MotdTrackerCog", addMotd},
		{"RankTrackerCog", addRank},
		{"StatusUpdaterCog", addStatus},
		{"VersionTrackerCog", addVersion},
		{"ZoneTrackerCog", addZone},
		{"JobTrackerCog", addJob},
	}
}

// wiring is what the cogs share while they register.
type wiring struct {
	bot *bot.Bot
	// ranks is the one rank cache that the auction, rank, and status
	// trackers share, as they shared the ranktracker module in Python.
	ranks *ranktracker.Ranks
	// cogs and pollers record what was added, in order, for tests.
	cogs    []string
	pollers []bot.Poller
	// owner is the Execute command.
	owner *owner.Command
}

func (w *wiring) addPoller(poller bot.Poller) {
	w.bot.AddPoller(poller)
	w.pollers = append(w.pollers, poller)
}

// register adds the trackers and commands in the order of app.load_cogs,
// then the owner commands, as create_bot did. Each poller is added as soon
// as it exists, so the bot closes it if a later cog fails.
func register(ctx context.Context, b *bot.Bot) (*wiring, error) {
	w := &wiring{bot: b, ranks: ranktracker.NewRanks(b.Services.HTTP, b.Root())}
	for _, c := range cogs() {
		if err := c.add(ctx, w); err != nil {
			return w, err
		}
		w.cogs = append(w.cogs, c.name)
	}
	// Python's Execute ran the owner's code with exec(). The Go command runs
	// a fixed list of named actions instead.
	command, err := owner.Register(b, owner.NewActions(ownerActionDeps(b, time.Now())))
	if err != nil {
		return w, err
	}
	w.owner = command
	return w, nil
}

// ownerActionDeps are what the owner actions read from the bot.
func ownerActionDeps(b *bot.Bot, started time.Time) owner.ActionDeps {
	deps := owner.ActionDeps{
		StateNames: stateNames(),
		StorageDir: b.Settings.StorageDir,
		Servers:    b.GuildIDs,
		Started:    started,
	}
	// A nil pointer in an interface would not read as missing, so only set
	// the ones that exist.
	if b.DB != nil {
		deps.State = b.DB
	}
	if b.Services.Catalog != nil {
		deps.Catalog = b.Services.Catalog
	}
	return deps
}

// stateNames are the state table rows the trackers and commands save.
func stateNames() []string {
	return []string{
		alpha.StateName,
		auctionhouse.StateName,
		firesale.StateName,
		job.StateName,
		logger.NoticeTracker,
		motd.StateName,
		ranktracker.StateName,
		version.StateName,
		zone.StateName,
	}
}

func addAlpha(ctx context.Context, w *wiring) error {
	b := w.bot
	tracker, err := alpha.New(ctx, alpha.Deps{
		DB:            b.DB,
		Status:        b.Services.Minecraft,
		Subscriptions: b.Subscriptions,
		Logger:        b.Root(),
	})
	if err != nil {
		return err
	}
	w.addPoller(tracker)
	return nil
}

// uploads returns the disk-backed upload queue for one collection.
func uploads(b *bot.Bot, db, collection string) *uploadspool.Spool {
	return uploadspool.New(b.Settings.StorageDir, db, collection,
		b.Services.Mongo.UploadQueue(b.Settings.MongoDBURI, db, collection),
		logging.Named(b.Root(), uploadspool.LoggerName))
}

func addAuction(ctx context.Context, w *wiring) error {
	b := w.bot
	active := uploads(b, auctionhouse.UploadDatabase, auctionhouse.ActiveCollection)
	ended := uploads(b, auctionhouse.UploadDatabase, auctionhouse.EndedCollection)
	tracker, err := auctionhouse.New(ctx, auctionhouse.Deps{
		ItemDB:        b.Services.Items,
		DB:            b.DB,
		HTTP:          b.Services.HTTP,
		Catalog:       b.Services.Catalog,
		Players:       b.Services.Mojang,
		Ranks:         w.ranks,
		POI:           poi{w.ranks},
		ActiveUploads: active,
		EndedUploads:  ended,
		Logger:        b.Root(),
	})
	if err != nil {
		return closeQueues(ctx, err, active, ended)
	}
	w.addPoller(tracker)
	return nil
}

func addFireSale(ctx context.Context, w *wiring) error {
	b := w.bot
	sales := uploads(b, firesale.Database, firesale.Collection)
	tracker, err := firesale.New(ctx, firesale.Deps{
		DB:            b.DB,
		HTTP:          b.Services.HTTP,
		Catalog:       b.Services.Catalog,
		Uploads:       sales,
		Subscriptions: b.Subscriptions,
		Logger:        b.Root(),
	})
	if err != nil {
		return closeQueues(ctx, err, sales)
	}
	w.addPoller(tracker)
	return nil
}

// closeQueues closes upload queues that a failed tracker never took and
// joins their errors to err.
func closeQueues(ctx context.Context, err error, queues ...*uploadspool.Spool) error {
	errs := []error{err}
	for _, queue := range queues {
		errs = append(errs, queue.Close(context.WithoutCancel(ctx)))
	}
	return errors.Join(errs...)
}

func addGuild(_ context.Context, w *wiring) error {
	guild.Register(w.bot)
	return nil
}

func addItemDB(_ context.Context, w *wiring) error {
	return itemdb.Register(w.bot)
}

func addLogger(ctx context.Context, w *wiring) error {
	_, err := logger.Register(ctx, w.bot)
	return err
}

func addMotd(ctx context.Context, w *wiring) error {
	b := w.bot
	tracker, err := motd.New(ctx, motd.Deps{
		DB:            b.DB,
		Status:        b.Services.Minecraft,
		HTTP:          b.Services.HTTP,
		Subscriptions: b.Subscriptions,
		Logger:        b.Root(),
	})
	if err != nil {
		return err
	}
	w.addPoller(tracker)
	return nil
}

func addRank(ctx context.Context, w *wiring) error {
	b := w.bot
	tracker, err := ranktracker.New(ctx, ranktracker.Deps{
		DB:            b.DB,
		Ranks:         w.ranks,
		Players:       b.Services.Mojang,
		Subscriptions: b.Subscriptions,
		Channels:      ranktracker.SessionChannels{Session: b.Session},
		Logger:        b.Root(),
	})
	if err != nil {
		return err
	}
	w.addPoller(tracker)
	return rankviews.Register(b, w.ranks)
}

func addStatus(_ context.Context, w *wiring) error {
	b := w.bot
	tracker, err := status.New(status.Deps{
		Presence: presence{b},
		Ranks:    w.ranks,
		Items:    b.Services.Items,
		Names:    b.Services.Catalog,
		Logger:   b.Root(),
	})
	if err != nil {
		return err
	}
	w.addPoller(tracker)
	return nil
}

func addVersion(ctx context.Context, w *wiring) error {
	b := w.bot
	tracker, err := version.New(ctx, version.Deps{
		DB:            b.DB,
		HTTP:          b.Services.HTTP,
		Subscriptions: b.Subscriptions,
		Logger:        b.Root(),
	})
	if err != nil {
		return err
	}
	w.addPoller(tracker)
	return nil
}

func addZone(ctx context.Context, w *wiring) error {
	b := w.bot
	tracker, err := zone.New(ctx, zone.Deps{
		DB:            b.DB,
		HTTP:          b.Services.HTTP,
		Subscriptions: b.Subscriptions,
		Logger:        b.Root(),
	})
	if err != nil {
		return err
	}
	w.addPoller(tracker)
	return nil
}

func addJob(ctx context.Context, w *wiring) error {
	b := w.bot
	tracker, err := job.New(ctx, job.Deps{
		DB:            b.DB,
		HTTP:          b.Services.HTTP,
		Subscriptions: b.Subscriptions,
		Logger:        b.Root(),
	})
	if err != nil {
		return err
	}
	w.addPoller(tracker)
	return nil
}

// poi is the auction tracker's view of the rank tracker's players of
// interest, Python's ranktracker.POI_UUIDS.
type poi struct{ ranks *ranktracker.Ranks }

func (p poi) Contains(uuid string) bool { return p.ranks.IsPOI(uuid) }
