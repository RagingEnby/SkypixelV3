package auctionhouse

import (
	"math"
	"time"
)

// scanOverlap is how far before the last snapshot a scan looks again. The API
// leaves many auctions out of a snapshot made just after they changed, and
// lists them in the next one with a last_updated before the first snapshot.
const scanOverlap time.Duration = time.Minute

// seenAuctions are the auctions of the last scanned snapshot that the next
// scan looks at again. It tells an auction that was already handled from one
// that the snapshot left out. Python has no such check and misses the latter.
//
// It is only kept in memory. The first scan after a restart has none and
// takes just the auctions that changed after the cursor, as Python does.
type seenAuctions struct {
	// since is the oldest last_updated for which updated is complete.
	since int64
	// updated maps an auction UUID to its last_updated.
	updated map[string]float64
}

// cutoff returns the oldest last_updated that a scan from the cursor takes.
func (s *seenAuctions) cutoff(cursor int64) int64 {
	if s == nil {
		return cursor
	}
	return min(cursor, max(cursor-scanOverlap.Milliseconds(), s.since))
}

// check reports whether the auction was listed before, and whether it has
// not changed since.
func (s *seenAuctions) check(record *auction, changedAt number) (known, same bool) {
	id, ok := record.uuid.value.(string)
	if s == nil || !ok {
		return false, false
	}
	last, known := s.updated[id]
	return known, known && last == changedAt.float()
}

// changedAt returns the auction's last_updated, or its start without one.
func (a *auction) changedAt() any {
	if a.lastUpdated.present {
		return a.lastUpdated.value
	}
	return a.start.or(0)
}

// next returns the auctions to remember after a scan of the given pages. It
// also keeps the earlier ones that are recent enough, in case a snapshot
// leaves out an auction that was listed before.
func (s *seenAuctions) next(pages []*Page) *seenAuctions {
	first := pages[0]
	oldestKept := first.LastUpdated - scanOverlap.Milliseconds()
	seen := &seenAuctions{since: oldestKept, updated: map[string]float64{}}
	if s != nil {
		for id, updated := range s.updated {
			if updated >= float64(oldestKept) {
				seen.updated[id] = updated
			}
		}
	}
	oldest := math.Inf(1)
	for _, page := range pages {
		for _, record := range page.auctions {
			at, ok := toNumber(record.changedAt())
			if !ok {
				continue
			}
			oldest = min(oldest, at.float())
			if id, ok := record.uuid.value.(string); ok && at.atLeast(oldestKept) {
				seen.updated[id] = at.float()
			}
		}
	}
	// The API lists the newest changes first, so pages that were not read
	// hold auctions as old as the oldest one read, or older.
	if int64(len(pages)) < first.pageCount() && oldest >= float64(oldestKept) {
		seen.since = first.LastUpdated
		if oldest < float64(first.LastUpdated) {
			seen.since = int64(oldest) + 1
		}
	}
	return seen
}
