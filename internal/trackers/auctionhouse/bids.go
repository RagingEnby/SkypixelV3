package auctionhouse

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

const (
	// bidOverlap is how far before the last checked snapshot a bid check
	// looks again. It covers a bid that reached the API a little late.
	bidOverlap time.Duration = time.Minute
	// endOverlap is how long after its saved end time an auction is still
	// looked for. A late bid can have extended it while the bot was down.
	// Looking for auctions that ended would read every page after a restart.
	endOverlap time.Duration = 10 * time.Minute
	// sweepHeadroom is how long before the next scan a bid check stops
	// reading pages, so the scan never waits for it.
	sweepHeadroom time.Duration = time.Second
)

// bidSweep is a check of one snapshot for new bids on followed auctions.
//
// The API lists auctions by last_updated, newest first, and a bid updates
// it. The check starts with the pages the scan has already read, then reads
// deeper pages until it reaches updates that an earlier check has seen.
// Usually the scan's pages are enough. After a restart nothing has been
// checked, so it goes on until it has seen every followed auction that has
// not ended.
type bidSweep struct {
	snapshot int64
	total    int64
	// pages are read but not checked yet.
	pages []*Page
	// next is the first page that is not read yet.
	next int
	// unseen are the followed auctions not found in this snapshot so far.
	// nil until the check starts.
	unseen map[string]struct{}
}

// auctionBid returns the highest bid of a decoded auction. ok is false for a
// BIN auction.
func auctionBid(record bson.D) (bid store.AuctionBid, ok bool) {
	if bin, _ := lookup(record, "bin"); truthy(bin) {
		return store.AuctionBid{}, false
	}
	id, _ := lookup(record, "uuid")
	bid.AuctionID, ok = id.(string)
	bid.Bid = wholeField(record, "highest_bid_amount")
	bid.EndsAt = wholeField(record, "end")
	bid.Bidder, bid.BidAt = topBidder(record, bid.Bid)
	return bid, ok
}

// topBidder returns who made the auction's bid of the given amount, and when.
func topBidder(record bson.D, amount int64) (bidder string, at int64) {
	value, _ := lookup(record, "bids")
	bids, _ := value.(bson.A)
	for _, value := range bids {
		bid, _ := value.(bson.D)
		if wholeField(bid, "amount") != amount {
			continue
		}
		id, _ := lookup(bid, "bidder")
		bidder, _ = id.(string)
		at = wholeField(bid, "timestamp")
	}
	return bidder, at
}

// wholeField returns an integer auction field, or 0 when it is missing or
// not an integer.
func wholeField(record bson.D, key string) int64 {
	value, _ := lookup(record, key)
	n, _ := value.(int)
	return int64(n)
}

// bidFields returns the record with at least the fields that the bid
// functions read. It does not decode the rest of a record that is not decoded
// yet.
func (a *auction) bidFields() (bson.D, error) {
	if a.doc != nil {
		return a.doc, nil
	}
	var record bson.D
	p := jsonParser{data: a.raw}
	err := p.each(func(key []byte) error {
		switch string(key) {
		case "uuid", "auction_id", "bin", "highest_bid_amount", "bids", "price", "buyer", "timestamp", "end":
			name := string(key)
			value, err := p.value()
			record = append(record, bson.E{Key: name, Value: value})
			return err
		}
		return p.skip()
	})
	return record, err
}

// finalBids returns the prices of ended auctions that were not BIN. The last
// bids of an auction can come after the last snapshot that lists it.
func finalBids(records []*auction) ([]store.AuctionBid, error) {
	var bids []store.AuctionBid
	for _, record := range records {
		fields, err := record.bidFields()
		if err != nil {
			return nil, err
		}
		if bin, _ := lookup(fields, "bin"); truthy(bin) {
			continue
		}
		id, _ := lookup(fields, "auction_id")
		price := wholeField(fields, "price")
		if text, ok := id.(string); ok && price > 0 {
			buyer, _ := lookup(fields, "buyer")
			bidder, _ := buyer.(string)
			// The page has no bid times. A bid that is only seen here came in
			// after the last snapshot, so shortly before the sale.
			bids = append(bids, store.AuctionBid{AuctionID: text, Bid: price, Bidder: bidder, BidAt: wholeField(fields, "timestamp")})
		}
	}
	return bids, nil
}

// saveFinals saves the prices of the followed auctions among t.finals. A
// failed save is tried again in the next poll.
func (t *Tracker) saveFinals(ctx context.Context) error {
	if len(t.finals) == 0 {
		return nil
	}
	followed, err := t.db.FollowedAuctions(ctx, 0)
	if err != nil {
		return err
	}
	var bids []store.AuctionBid
	for _, final := range t.finals {
		if _, ok := followed[final.AuctionID]; ok {
			bids = append(bids, final)
		}
	}
	if err := t.db.SaveBids(ctx, bids); err != nil {
		return err
	}
	t.finals = nil
	return nil
}

// checkBids runs the pending bid check, reading pages for at most budget.
// Pages the scan already read are checked even without a budget. A check that
// runs out of time goes on in the next poll, or starts over from the newest
// page when there is a new snapshot by then. Errors are logged: bids must not
// hold back the scans.
func (t *Tracker) checkBids(ctx context.Context, budget time.Duration) {
	if t.sweep == nil {
		return
	}
	err := safego.Call(func() error { return t.runSweep(ctx, t.sweep, budget) })
	switch {
	case err == nil || ctx.Err() != nil:
	case errors.Is(err, errSnapshotChanged):
		// The next scan reads the new snapshot and starts a new check.
		t.sweep = nil
		t.logger.Debug("A new auction snapshot interrupted the bid check.")
	default:
		t.logger.Warn("Cannot check auctions for new bids.", "error", err)
	}
}

func (t *Tracker) runSweep(ctx context.Context, s *bidSweep, budget time.Duration) error {
	if s.unseen == nil {
		followed, err := t.db.FollowedAuctions(ctx, s.snapshot-endOverlap.Milliseconds())
		if err != nil {
			return err
		}
		s.unseen = followed
	}
	if len(s.unseen) == 0 {
		t.finishSweep(s)
		return nil
	}
	done, err := t.checkPages(ctx, s)
	if err != nil || done || budget <= 0 {
		return err
	}
	fetchCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// One page is usually enough, so read more at once only when it was not.
	for batch := 1; ; batch = min(batch*2, t.pageConcurrency) {
		pages := make([]*Page, min(int64(batch), s.total-int64(s.next)))
		err := parallel(fetchCtx, len(pages), func(i int) error {
			page, err := t.source.Active(fetchCtx, s.next+i)
			if err != nil {
				return err
			}
			if page.LastUpdated != s.snapshot {
				return errSnapshotChanged
			}
			pages[i] = page
			return nil
		})
		if err != nil {
			if fetchCtx.Err() != nil && !errors.Is(err, errSnapshotChanged) {
				t.logger.Debug(fmt.Sprintf("The bid check stopped at page %d of %d for the next scan.", s.next, s.total))
				return ctx.Err()
			}
			return err
		}
		s.pages = pages
		s.next += len(pages)
		if done, err := t.checkPages(ctx, s); err != nil || done {
			return err
		}
	}
}

// checkPages saves the bids on the pages that are read, and reports whether
// the check is complete. A page is dropped once its bids are saved, so a
// failed save is tried again.
func (t *Tracker) checkPages(ctx context.Context, s *bidSweep) (bool, error) {
	for len(s.pages) > 0 {
		page := s.pages[0]
		bids, oldest, err := t.pageBids(page, s)
		if err != nil {
			return false, err
		}
		if err := t.db.SaveBids(ctx, bids); err != nil {
			return false, err
		}
		s.pages = s.pages[1:]
		for _, bid := range bids {
			delete(s.unseen, bid.AuctionID)
		}
		if len(page.auctions) == 0 || len(s.unseen) == 0 || oldest < float64(t.bidsChecked) {
			t.finishSweep(s)
			return true, nil
		}
	}
	if int64(s.next) >= s.total {
		t.finishSweep(s)
		return true, nil
	}
	return false, nil
}

// pageBids returns the bids of the followed auctions on a page that changed
// since the last finished check, and the page's oldest update time.
func (t *Tracker) pageBids(page *Page, s *bidSweep) ([]store.AuctionBid, float64, error) {
	var bids []store.AuctionBid
	oldest := math.Inf(1)
	for _, record := range page.auctions {
		updated := record.lastUpdated
		if !updated.present {
			updated = record.start
		}
		if at, ok := toNumber(updated.or(0)); ok {
			oldest = min(oldest, at.float())
			if !at.atLeast(t.bidsChecked) {
				continue
			}
		}
		fields, err := record.bidFields()
		if err != nil {
			return nil, 0, err
		}
		bid, ok := auctionBid(fields)
		if _, followed := s.unseen[bid.AuctionID]; ok && followed {
			bids = append(bids, bid)
		}
	}
	return bids, oldest, nil
}

func (t *Tracker) finishSweep(s *bidSweep) {
	t.bidsChecked = s.snapshot - bidOverlap.Milliseconds()
	t.sweep = nil
}
