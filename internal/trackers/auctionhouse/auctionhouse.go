// Package auctionhouse scans the SkyBlock auction house. It ports
// skypixel/trackers/auctionhouse.py: every new auction is checked against
// the alert rules, and every new, updated, and ended auction is uploaded to
// MongoDB with its decoded item.
//
// The scan reads the same pages, sends the same alerts, saves the same
// cursors, and uploads the same documents as the Python tracker. It is
// faster in three ways: it reads the pages it expects to need at once, it
// decodes only the auction fields it filters on until it knows which
// auctions it keeps, and it decodes items in parallel and remembers recent
// ones, so an auction seen again is not decoded again.
package auctionhouse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

const (
	// Name is the Python cog class name.
	Name string = "AuctionTrackerCog"
	// Interval is the wait between polls when a poll fails.
	Interval time.Duration = 15 * time.Second
	// LoggerName is the Python module logger name.
	LoggerName string = "skypixel.trackers.auctionhouse"
	// StateName is the tracker's row in the state table. It holds the scan
	// cursors.
	StateName string = "auctions"
	// MaxCursorAge is how old a saved cursor may be at startup. After a
	// longer outage the scan starts fresh instead of alerting on every
	// auction made while the bot was down.
	MaxCursorAge time.Duration = 10 * time.Minute
	// UploadDatabase and the two collections are where auctions are stored.
	UploadDatabase   string = "SkyBlock"
	ActiveCollection string = "auctions"
	EndedCollection  string = "ended_auctions"
	// DefaultPageConcurrency is how many active pages a scan reads at once.
	DefaultPageConcurrency int = 4
	// alertConcurrency is how many alerts are built at once, as Python's
	// scan semaphore allowed 20 auctions at a time.
	alertConcurrency int = 20
)

// Cursor keys in the saved state.
const (
	activeCursor = "active"
	endedCursor  = "ended"
)

// Players looks up Minecraft accounts. *mojang.Client implements it.
type Players interface {
	Get(ctx context.Context, identifier string) (*mojang.Player, error)
}

// Ranks looks up a player's rank name, with Minecraft color codes, as
// Python's ranktracker.get_rankname does.
type Ranks interface {
	Rankname(ctx context.Context, uuid string) (string, error)
}

// POI is the set of players of interest, Python's ranktracker.POI_UUIDS. The
// rank tracker changes it while the bot runs, so it is asked on each auction.
type POI interface {
	Contains(uuid string) bool
}

// Uploads queues documents for MongoDB. *mongostore.UploadQueue implements
// it.
type Uploads interface {
	Append(doc bson.D) error
	Flush(ctx context.Context) error
	Close(ctx context.Context) error
}

// Deps is what the tracker needs.
type Deps struct {
	ItemDB  *mongostore.ItemRepository
	DB      *store.DB
	HTTP    *httpx.Client
	Catalog *catalog.Catalog
	Players Players
	Ranks   Ranks
	POI     POI
	// Mongo and MongoURI make the two upload queues, as the Python cog made
	// them from bot.settings.mongodb_uri. ActiveUploads and EndedUploads,
	// when set, are used instead.
	Mongo         *mongostore.Clients
	MongoURI      string
	ActiveUploads Uploads
	EndedUploads  Uploads
	// Logger is the bot's root logger. nil means slog.Default().
	Logger *slog.Logger
	// PageConcurrency is how many active pages a scan reads at once. 0 means
	// DefaultPageConcurrency, and 1 reads them one by one as Python did.
	PageConcurrency int
	// ItemCacheSize is the size of each item cache generation. 0 means
	// DefaultItemCacheSize, and a negative size turns the cache off.
	ItemCacheSize int
	// Now returns the current time. nil means time.Now.
	Now func() time.Time
}

// Tracker scans the auction house. It is safe for one Poll at a time.
type Tracker struct {
	// twins finds the other Seymour pieces with an item's exact hex. nil
	// without an item database. Tests replace it.
	twins   func(ctx context.Context, itemUUID, code string) ([]mongostore.SeymourPiece, error)
	cursors *store.State[json.RawMessage]
	db      *store.DB
	catalog *catalog.Catalog
	players Players
	ranks   Ranks
	poi     POI
	active  *uploadSpool
	ended   *uploadSpool
	logger  *slog.Logger
	now     func() time.Time
	items   *itemCache

	pageConcurrency int
	// source reads the auction API. Tests replace it.
	source pageSource
	// decode decodes one auction's item data. Tests replace it, as the
	// Python tests patched decode_single.
	decode func(itemBytes string) (nbt.Compound, error)
	// build makes the alerts of one rule. Tests replace it, as the Python
	// tests patched build_alerts.
	build func(ctx context.Context, r *rule, info *auctionInfo) ([]store.Alert, error)

	// mu guards the cursors and late poll counts, which the two scanners
	// change while they run at once.
	mu         sync.Mutex
	lastActive int64
	lastEnded  int64
	lateActive int
	lateEnded  int
	// saveMu makes each cursor save compare and write as one step.
	saveMu sync.Mutex

	// seen are the auctions the active scan has already handled, or nil.
	// Only the active scan uses it.
	seen *seenAuctions
	// sweep is the unfinished check of the newest snapshot for new bids, or
	// nil. The active scan sets it, and Poll runs it after the scans.
	sweep *bidSweep
	// finals are the prices of ended auctions that are not saved yet. The
	// ended scan adds them, and Poll saves them after the scans.
	finals []store.AuctionBid
	// bidsChecked is the time, in milliseconds, up to which every bid on a
	// followed auction is saved. 0 means nothing was checked yet.
	bidsChecked int64
}

// New loads the saved scan cursors. A cursor older than MaxCursorAge, or one
// that is not an integer, starts at 0, so the first scan only sets it.
func New(ctx context.Context, deps Deps) (*Tracker, error) {
	switch {
	case deps.DB == nil:
		return nil, errors.New("auctionhouse: Deps.DB is required")
	case deps.HTTP == nil:
		return nil, errors.New("auctionhouse: Deps.HTTP is required")
	case deps.Catalog == nil:
		return nil, errors.New("auctionhouse: Deps.Catalog is required")
	case deps.Players == nil || deps.Ranks == nil || deps.POI == nil:
		return nil, errors.New("auctionhouse: Deps.Players, Deps.Ranks, and Deps.POI are required")
	}
	active, ended := deps.ActiveUploads, deps.EndedUploads
	if active == nil || ended == nil {
		if deps.Mongo == nil {
			return nil, errors.New("auctionhouse: Deps.Mongo or both upload queues are required")
		}
		if active == nil {
			active = deps.Mongo.UploadQueue(deps.MongoURI, UploadDatabase, ActiveCollection)
		}
		if ended == nil {
			ended = deps.Mongo.UploadQueue(deps.MongoURI, UploadDatabase, EndedCollection)
		}
	}
	cursors, err := store.NewState[json.RawMessage](ctx, deps.DB, StateName)
	if err != nil {
		return nil, err
	}
	root := deps.Logger
	if root == nil {
		root = slog.Default()
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	pageConcurrency := deps.PageConcurrency
	if pageConcurrency <= 0 {
		pageConcurrency = DefaultPageConcurrency
	}
	cacheSize := deps.ItemCacheSize
	if cacheSize == 0 {
		cacheSize = DefaultItemCacheSize
	}
	t := &Tracker{
		cursors:         cursors,
		db:              deps.DB,
		catalog:         deps.Catalog,
		players:         deps.Players,
		ranks:           deps.Ranks,
		poi:             deps.POI,
		active:          newUploadSpool(deps.DB.Path(), ActiveCollection, active),
		ended:           newUploadSpool(deps.DB.Path(), EndedCollection, ended),
		logger:          logging.Named(root, LoggerName),
		now:             now,
		items:           newItemCache(cacheSize),
		pageConcurrency: pageConcurrency,
		source:          httpSource{client: deps.HTTP, activeURL: ActiveURL, endedURL: EndedURL},
		decode:          nbt.DecodeSingle,
	}
	t.build = t.buildAlerts
	if deps.ItemDB != nil {
		t.twins = deps.ItemDB.SeymourDuplicates
	}
	fresh := float64(now().UnixNano())/1e6 - float64(MaxCursorAge.Milliseconds())
	t.lastActive = t.loadCursor(activeCursor, fresh)
	t.lastEnded = t.loadCursor(endedCursor, fresh)
	return t, nil
}

func (t *Tracker) loadCursor(name string, fresh float64) int64 {
	raw, ok := t.cursors.Get(name)
	if !ok {
		return 0
	}
	value, err := parseJSON(raw)
	if err != nil {
		return 0
	}
	// Python's isinstance(cursor, int) is also true for a bool, but a bool
	// is never at least fresh.
	cursor, isInt := value.(int)
	if !isInt || float64(cursor) < fresh {
		return 0
	}
	return int64(cursor)
}

// Name returns the Python cog class name.
func (t *Tracker) Name() string { return Name }

// Interval returns the wait after a failed poll.
func (t *Tracker) Interval() time.Duration { return Interval }

// Logger returns the tracker's module logger.
func (t *Tracker) Logger() *slog.Logger { return t.logger }

// Cursors returns the snapshot times of the last active and ended scans, in
// milliseconds. 0 means the scanner has not run.
func (t *Tracker) Cursors() (active, ended int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastActive, t.lastEnded
}

// Close uploads the queued auctions and releases both upload queues. Both
// queues are closed even when one fails.
func (t *Tracker) Close(ctx context.Context) error {
	return both(func() error { return t.active.Close(ctx) }, func() error { return t.ended.Close(ctx) })
}

// uploadQueue uploads both queues. Both run even when one fails.
func (t *Tracker) uploadQueue(ctx context.Context) error {
	return both(func() error { return t.active.Flush(ctx) }, func() error { return t.ended.Flush(ctx) })
}

// both runs two calls at once and waits for both, like Python's
// finish_tasks. A panic in either call comes back as a *safego.PanicError.
func both(first, second func() error) error {
	var wg sync.WaitGroup
	var secondErr error
	wg.Go(func() { secondErr = safego.Call(second) })
	firstErr := safego.Call(first)
	wg.Wait()
	return errors.Join(firstErr, secondErr)
}

// Poll runs both scanners at once, uploads what they found, and saves the
// cursors. It returns the wait until the next API update. A scanner error is
// returned after the uploads and the save, so one failed scanner does not
// hold back the other's work. A panic in a scanner is returned as that
// scanner's error.
func (t *Tracker) Poll(ctx context.Context) (time.Duration, error) {
	var activeDelay, endedDelay time.Duration
	var activeErr, endedErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		defer safego.Recover(&activeErr)
		activeDelay, activeErr = t.scanActive(ctx)
	})
	wg.Go(func() {
		defer safego.Recover(&endedErr)
		endedDelay, endedErr = t.scanEnded(ctx)
	})
	wg.Wait()
	// Save these before the uploads, which can take long while MongoDB is
	// down. A shutdown then would lose them, because the API lists ended
	// auctions for only a minute.
	if err := safego.Call(func() error { return t.saveFinals(ctx) }); err != nil && ctx.Err() == nil {
		t.logger.Warn("Cannot save the final bids of ended auctions.", "error", err)
	}
	if err := t.uploadQueue(ctx); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// The queues keep failed batches, so the next poll retries them.
		// Scanning keeps its own schedule while MongoDB is down.
		t.logger.Error("Cannot upload auction records.", "error", err)
	}
	if err := t.saveCursors(ctx, nil); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		t.logger.Error("Cannot save the auction scan cursors.", "error", err)
	}
	if activeErr != nil || endedErr != nil {
		// The runner waits its own interval after an error, so read no pages.
		t.checkBids(ctx, 0)
		if activeErr != nil {
			return 0, activeErr
		}
		return 0, endedErr
	}
	// The bid check uses the wait before the next scan, and gives back what
	// is left of it.
	delay, started := min(activeDelay, endedDelay), t.now()
	t.checkBids(ctx, delay-sweepHeadroom)
	delay -= t.now().Sub(started)
	// The runner waits at least a second, as Python's max(delay, 1.0) did.
	// Return that here too, because a zero delay means the default interval.
	return max(delay, time.Second), nil
}

// saveCursors saves the scan cursors, and in the same transaction any new
// alerts. Unchanged cursors with no alerts are not written.
func (t *Tracker) saveCursors(ctx context.Context, alerts []store.Alert) error {
	t.saveMu.Lock()
	defer t.saveMu.Unlock()
	active, ended := t.Cursors()
	if len(alerts) == 0 && cursorsSaved(t.cursors.Data(), active, ended) {
		return nil
	}
	data := store.NewMap[json.RawMessage](2)
	data.Set(activeCursor, json.RawMessage(strconv.FormatInt(active, 10)))
	data.Set(endedCursor, json.RawMessage(strconv.FormatInt(ended, 10)))
	return t.cursors.Replace(ctx, data, alerts)
}

// cursorsSaved reports whether the saved state equals the two cursors, as
// Python's dict comparison would: the same two keys and equal numbers.
func cursorsSaved(saved *store.Map[json.RawMessage], active, ended int64) bool {
	if saved.Len() != 2 {
		return false
	}
	for key, cursor := range map[string]int64{activeCursor: active, endedCursor: ended} {
		raw, ok := saved.Get(key)
		if !ok {
			return false
		}
		value, err := parseJSON(raw)
		if err != nil {
			return false
		}
		n, isNumber := toNumber(value)
		if !isNumber || !n.equals(cursor) {
			return false
		}
	}
	return true
}

type scanner int

const (
	activeScanner scanner = iota
	endedScanner
)

// nextDelay waits for the next API update, backing off while the API is
// late: 1, 2, 4, 8, then 16 seconds.
func (t *Tracker) nextDelay(which scanner, lastUpdated int64, changed bool) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	late := &t.lateActive
	if which == endedScanner {
		late = &t.lateEnded
	}
	if changed {
		*late = 0
	}
	now := float64(t.now().UnixNano()) / 1e9
	untilUpdate := float64(lastUpdated)/1000 + 60 - now
	if untilUpdate > 0 {
		return time.Duration(untilUpdate * float64(time.Second))
	}
	polls := *late
	*late = polls + 1
	return time.Duration(min(1<<min(polls, 4), 16)) * time.Second
}

// scanActive reads the active auction pages that changed since the last
// scan. New auctions are checked against the alert rules, and new and
// updated auctions are queued for upload. The alerts are saved with the new
// cursor in one transaction, so a failed save sends nothing and the next
// scan finds the same auctions again.
func (t *Tracker) scanActive(ctx context.Context) (time.Duration, error) {
	first, err := t.source.Active(ctx, 0)
	if err != nil {
		return 0, err
	}
	t.mu.Lock()
	if t.lastActive == 0 {
		t.lastActive = first.LastUpdated
	}
	cursor := t.lastActive
	t.mu.Unlock()
	// A stale cached snapshot can be older than the cursor. Moving the
	// cursor back would make the next scan alert on the same auctions again.
	changed := first.LastUpdated > cursor
	if changed {
		if err := t.scanActivePages(ctx, first, cursor); err != nil {
			return 0, err
		}
	} else if t.seen == nil && first.LastUpdated == cursor {
		// The first poll after a start found no new snapshot. This is the
		// one that the next scan continues from.
		t.seen = t.seen.next([]*Page{first})
	}
	active, _ := t.Cursors()
	return t.nextDelay(activeScanner, active, changed), nil
}

func (t *Tracker) scanActivePages(ctx context.Context, first *Page, cursor int64) error {
	pages, err := t.activePages(ctx, first, cursor)
	if err != nil {
		return err
	}
	cutoff := t.seen.cutoff(cursor)
	var kept []*auction
	var fresh []bool
	for _, page := range pages {
		count := 0
		for _, record := range page.auctions {
			changedAt, err := asNumber(record.changedAt(), "last_updated")
			if err != nil {
				return err
			}
			if !changedAt.atLeast(cutoff) {
				continue
			}
			known, same := t.seen.check(record, changedAt)
			if same {
				continue
			}
			start, err := asNumber(record.start.or(0), "start")
			if err != nil {
				return err
			}
			kept = append(kept, record)
			fresh = append(fresh, !known && start.atLeast(cutoff))
			count++
		}
		t.logger.Debug(fmt.Sprintf("got %d auctions", count))
	}
	items, err := t.decodeRecords(ctx, kept, "uuid")
	if err != nil {
		return err
	}
	alerts, err := t.processActive(ctx, kept, items, fresh)
	if err != nil {
		return err
	}
	if err := t.active.checkpoint(ctx); err != nil {
		return fmt.Errorf("save active auction uploads: %w", err)
	}
	t.mu.Lock()
	scanned := t.lastActive
	t.lastActive = first.LastUpdated
	t.mu.Unlock()
	if err := t.saveCursors(ctx, alerts); err != nil {
		t.mu.Lock()
		t.lastActive = scanned
		t.mu.Unlock()
		return err
	}
	t.seen = t.seen.next(pages)
	t.sweep = &bidSweep{snapshot: first.LastUpdated, total: first.pageCount(), pages: pages, next: len(pages)}
	t.logger.Debug("processed auctions")
	return nil
}

// decodeRecords decodes the whole records, in parallel, and then their
// items.
func (t *Tracker) decodeRecords(ctx context.Context, records []*auction, idKey string) ([]decodedItem, error) {
	err := parallel(ctx, len(records), func(i int) error { return records[i].decode() })
	if err != nil {
		return nil, err
	}
	return t.decodeItems(ctx, records, idKey)
}

// scanEnded queues the auctions that ended since the last scan for upload.
func (t *Tracker) scanEnded(ctx context.Context) (time.Duration, error) {
	data, err := t.source.Ended(ctx)
	if err != nil {
		return 0, err
	}
	// Some sales are listed a snapshot late, so take the final bids from the
	// whole page and not only from the sales after the cursor.
	final, err := finalBids(data.auctions)
	if err != nil {
		return 0, err
	}
	t.finals = append(t.finals, final...)
	t.mu.Lock()
	if t.lastEnded == 0 {
		t.lastEnded = data.LastUpdated
	}
	cursor := t.lastEnded
	t.mu.Unlock()
	// Never move the cursor back to an older, stale snapshot.
	changed := data.LastUpdated > cursor
	if changed {
		var kept []*auction
		for _, record := range data.auctions {
			endedAt, err := asNumber(record.timestamp.or(0), "timestamp")
			if err != nil {
				return 0, err
			}
			if endedAt.atLeast(cursor) {
				kept = append(kept, record)
			}
		}
		t.logger.Debug(fmt.Sprintf("got %d ended auctions", len(kept)))
		items, err := t.decodeRecords(ctx, kept, "auction_id")
		if err != nil {
			return 0, err
		}
		for i, record := range kept {
			t.logAuction(record.doc, items[i], true)
		}
		if err := t.ended.checkpoint(ctx); err != nil {
			return 0, fmt.Errorf("save ended auction uploads: %w", err)
		}
		t.mu.Lock()
		t.lastEnded = data.LastUpdated
		t.mu.Unlock()
		t.logger.Debug("processed ended auctions")
	}
	_, ended := t.Cursors()
	return t.nextDelay(endedScanner, ended, changed), nil
}

// uploadDoc ports log_auction's document: the auction without its raw item
// bytes, with the decoded item as item_data, and its ID as _id. The keys
// keep Python's order.
func uploadDoc(record bson.D, item nbt.Compound, ended bool) (bson.D, error) {
	idKey := "uuid"
	if ended {
		idKey = "auction_id"
	}
	doc := make(bson.D, 0, len(record)+1)
	var id any
	found := false
	for _, entry := range record {
		switch entry.Key {
		case "item_bytes":
		case idKey:
			id, found = entry.Value, true
		default:
			doc = append(doc, entry)
		}
	}
	// item_data goes in before the ID is moved, as in Python.
	doc = setField(doc, "item_data", item)
	if !found {
		return nil, keyError(idKey)
	}
	return setField(doc, "_id", id), nil
}

// logAuction queues one auction for upload and reports whether it was
// queued. It logs what went wrong, as Python's process_auction did.
func (t *Tracker) logAuction(record bson.D, item decodedItem, ended bool) bool {
	if !item.ok {
		idKey := "uuid"
		if ended {
			idKey = "auction_id"
		}
		id, _ := lookup(record, idKey)
		t.logger.Warn(fmt.Sprintf("Skipped malformed item data in auction %s.", pyStr(id)))
		return false
	}
	queue := t.active
	if ended {
		queue = t.ended
	}
	doc, err := uploadDoc(record, item.item, ended)
	if err == nil {
		err = queue.Append(doc)
	}
	if err != nil {
		t.logger.Error("Cannot process auction record.", "error", err)
		return false
	}
	return true
}

// pendingBuild is one rule's alert for one auction.
type pendingBuild struct {
	rule   *rule
	info   *auctionInfo
	alerts []store.Alert
	err    error
}

// processActive queues each auction for upload and returns the alerts of
// the new ones, in page, auction, and rule order. One failed alert, such as
// a failed rank lookup, is logged and does not drop the other alerts.
func (t *Tracker) processActive(ctx context.Context, records []*auction, items []decodedItem, fresh []bool) ([]store.Alert, error) {
	var builds []*pendingBuild
	for i, record := range records {
		if !t.logAuction(record.doc, items[i], false) || !fresh[i] {
			continue
		}
		matched, info, err := t.auctionRules(record.doc, items[i].item)
		if err != nil {
			t.logger.Error("Cannot process auction record.", "error", err)
			continue
		}
		for _, r := range matched {
			builds = append(builds, &pendingBuild{rule: r, info: info})
		}
	}
	t.runBuilds(ctx, builds)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var alerts []store.Alert
	for _, build := range builds {
		if build.err != nil {
			t.logger.Error("Cannot process auction record.", "error", build.err)
			continue
		}
		alerts = append(alerts, build.alerts...)
	}
	return alerts, nil
}

// auctionRules returns the rules that fire for a new auction. An item
// without a UUID fires none.
func (t *Tracker) auctionRules(record bson.D, item nbt.Compound) ([]*rule, *auctionInfo, error) {
	attributes, err := extraAttributes(item)
	if err != nil {
		return nil, nil, err
	}
	if uuid, _ := attributes.Get("uuid"); !truthy(uuid) {
		return nil, nil, nil
	}
	info, err := t.readInfo(record, item)
	if err != nil {
		return nil, nil, err
	}
	matched, err := t.matchingRules(info)
	if err != nil {
		return nil, nil, err
	}
	return matched, info, nil
}

// runBuilds builds the alerts, up to alertConcurrency at a time. A panic in
// a build becomes that build's error.
func (t *Tracker) runBuilds(ctx context.Context, builds []*pendingBuild) {
	slots := make(chan struct{}, alertConcurrency)
	var wg sync.WaitGroup
	for _, build := range builds {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer safego.Recover(&build.err)
			build.alerts, build.err = t.build(ctx, build.rule, build.info)
		})
	}
	wg.Wait()
}

// onAuction ports on_auction for one active auction: queue it for upload
// and, when it is new, return its alerts. Errors are logged.
func (t *Tracker) onAuction(ctx context.Context, record bson.D, item nbt.Compound, isNew bool) ([]store.Alert, error) {
	return t.processActive(ctx, []*auction{newAuction(record)}, []decodedItem{{item: item, ok: true}}, []bool{isNew})
}
