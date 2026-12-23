package auctionhouse

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
)

const (
	// ActiveURL is the active auction list. %d takes the page number.
	ActiveURL string = "https://api.hypixel.net/v2/skyblock/auctions?page=%d"
	// EndedURL lists the auctions that ended in the last minute.
	EndedURL string = "https://api.hypixel.net/v2/skyblock/auctions_ended"
)

var (
	errNoAuctions = &DataError{Message: "The auction API did not return a timestamp and auctions list."}
	errNotObject  = &DataError{Message: "Each auction must be a JSON object."}
	errPageCount  = &DataError{Message: "The auction API page count is not a number."}
	// errSnapshotChanged means Hypixel published a new snapshot while the
	// scan read its pages, so the pages do not fit together.
	errSnapshotChanged = &DataError{Message: "The auction API changed snapshots between pages."}
	errInvalidUTF8     = errors.New("the auction API response is not valid UTF-8")
)

// Page is one auction API response: its snapshot time, its page count, and
// its auctions. It is the port of Python's AuctionPage.
type Page struct {
	// LastUpdated is the snapshot time in milliseconds.
	LastUpdated int64
	// TotalPages is the page count, or 0 when HasTotalPages is false.
	TotalPages    int64
	HasTotalPages bool
	auctions      []*auction
}

// Len returns the number of auctions on the page.
func (p *Page) Len() int { return len(p.auctions) }

// pageCount is Python's page.get("totalPages", 1).
func (p *Page) pageCount() int64 {
	if p.HasTotalPages {
		return p.TotalPages
	}
	return 1
}

// field is one skimmed top-level auction field.
type field struct {
	value   any
	present bool
}

// or returns the field's value, or fallback when the field is missing, like
// Python's dict.get(key, fallback).
func (f field) or(fallback any) any {
	if f.present {
		return f.value
	}
	return fallback
}

// auction is one auction record. Reading a page skims each record for the
// fields the scanners filter on. The whole record is decoded only for the
// auctions a scan keeps.
type auction struct {
	raw         []byte
	uuid        field
	start       field
	lastUpdated field
	timestamp   field
	// doc is the whole record, set by decode.
	doc bson.D
}

// decode reads the whole record. The page parser has already validated it.
func (a *auction) decode() error {
	if a.doc != nil {
		return nil
	}
	value, err := parseJSON(a.raw)
	if err != nil {
		return err
	}
	doc, ok := value.(bson.D)
	if !ok {
		return errNotObject
	}
	a.doc = doc
	return nil
}

// newAuction returns a decoded auction record, as tests and benchmarks build
// them.
func newAuction(doc bson.D) *auction {
	a := &auction{doc: doc}
	a.uuid.value, a.uuid.present = lookup(doc, "uuid")
	a.start.value, a.start.present = lookup(doc, "start")
	a.lastUpdated.value, a.lastUpdated.present = lookup(doc, "last_updated")
	a.timestamp.value, a.timestamp.present = lookup(doc, "timestamp")
	return a
}

// ParsePage reads an auction API response and checks it as Python's
// validate_auctions does. Only the fields the scanners filter on are decoded
// here.
func ParsePage(data []byte) (*Page, error) {
	// Python's json.loads rejects bytes that are not UTF-8.
	if !utf8.Valid(data) {
		return nil, errInvalidUTF8
	}
	p := jsonParser{data: data}
	if p.peek() != '{' {
		if err := p.skip(); err != nil {
			return nil, err
		}
		if err := p.end(); err != nil {
			return nil, err
		}
		return nil, errNoAuctions
	}
	var lastUpdated, totalPages field
	var auctions []*auction
	isList, allObjects := false, true
	err := p.each(func(key []byte) error {
		switch string(key) {
		case "lastUpdated":
			value, err := p.value()
			lastUpdated = field{value: value, present: true}
			return err
		case "totalPages":
			value, err := p.value()
			totalPages = field{value: value, present: true}
			return err
		case "auctions":
			// A repeated key replaces the earlier list, as in a Python dict.
			auctions, isList, allObjects = nil, p.peek() == '[', true
			if !isList {
				return p.skip()
			}
			return p.eachElement(func(int) error {
				if p.peek() != '{' {
					allObjects = false
					return p.skip()
				}
				record, err := p.skimAuction()
				auctions = append(auctions, record)
				return err
			})
		}
		return p.skip()
	})
	if err != nil {
		return nil, err
	}
	if err := p.end(); err != nil {
		return nil, err
	}
	updated, ok := pyInt(lastUpdated)
	if !ok || !isList {
		return nil, errNoAuctions
	}
	if !allObjects {
		return nil, errNotObject
	}
	page := &Page{LastUpdated: updated, auctions: auctions}
	if totalPages.present {
		count, ok := pyInt(totalPages)
		if !ok {
			return nil, errPageCount
		}
		page.TotalPages, page.HasTotalPages = count, true
	}
	return page, nil
}

// pyInt returns a field that Python's isinstance(value, int) accepts. Python
// also accepts an integer above int64; the API never sends one, so it is
// refused here.
func pyInt(f field) (int64, bool) {
	if !f.present {
		return 0, false
	}
	switch v := f.value.(type) {
	case int:
		return int64(v), true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// skimAuction reads one auction object, keeping its bytes and the fields
// the scanners filter on. Other values are validated and skipped.
func (p *jsonParser) skimAuction() (*auction, error) {
	p.space()
	start := p.pos
	record := &auction{}
	err := p.each(func(key []byte) error {
		var target *field
		switch string(key) {
		case "uuid":
			target = &record.uuid
		case "start":
			target = &record.start
		case "last_updated":
			target = &record.lastUpdated
		case "timestamp":
			target = &record.timestamp
		default:
			return p.skip()
		}
		value, err := p.value()
		*target = field{value: value, present: true}
		return err
	})
	record.raw = p.data[start:p.pos]
	return record, err
}

// GetActiveAuctions reads one page of the active auction list.
func GetActiveAuctions(ctx context.Context, client *httpx.Client, page int) (*Page, error) {
	return getPage(ctx, client, fmt.Sprintf(ActiveURL, page))
}

// GetEndedAuctions reads the auctions that ended in the last minute.
func GetEndedAuctions(ctx context.Context, client *httpx.Client) (*Page, error) {
	return getPage(ctx, client, EndedURL)
}

func getPage(ctx context.Context, client *httpx.Client, url string) (*Page, error) {
	response, err := client.Get(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := response.Check(); err != nil {
		return nil, err
	}
	page, err := ParsePage(response.Body)
	if err != nil && !isDataError(err) {
		return nil, fmt.Errorf("decode %s: %w", httpx.SafeURL(url), err)
	}
	return page, err
}

func isDataError(err error) bool {
	var dataErr *DataError
	return errors.As(err, &dataErr)
}

// pageSource reads the auction API. Tests replace it, as the Python tests
// patched get_active_auctions and get_ended_auctions.
type pageSource interface {
	Active(ctx context.Context, page int) (*Page, error)
	Ended(ctx context.Context) (*Page, error)
}

// httpSource reads the auction API over HTTP.
type httpSource struct {
	client    *httpx.Client
	activeURL string
	endedURL  string
}

func (s httpSource) Active(ctx context.Context, page int) (*Page, error) {
	return getPage(ctx, s.client, fmt.Sprintf(s.activeURL, page))
}

func (s httpSource) Ended(ctx context.Context) (*Page, error) {
	return getPage(ctx, s.client, s.endedURL)
}

// minStart is Python's min(as_number(a.get("start", 0), "start") for a in
// page["auctions"]) for a page with auctions.
func (p *Page) minStart() (number, error) {
	var lowest number
	for i, record := range p.auctions {
		start, err := asNumber(record.start.or(0), "start")
		if err != nil {
			return number{}, err
		}
		// min() keeps the first value and replaces it only with a smaller one.
		if i == 0 || start.less(lowest) {
			lowest = start
		}
	}
	return lowest, nil
}

// startRange returns the newest and oldest numeric start on the page, for
// estimating how many pages a scan needs. ok is false when no start is a
// finite number.
func (p *Page) startRange() (newest, oldest float64, ok bool) {
	newest, oldest = math.Inf(-1), math.Inf(1)
	for _, record := range p.auctions {
		start, isNumber := toNumber(record.start.or(0))
		f := start.float()
		if !isNumber || math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}
		newest, oldest, ok = max(newest, f), min(oldest, f), true
	}
	return newest, oldest, ok
}

// needsNextPage is the loop condition of Python's active_scanner: read the
// next page while this page has auctions, there are more pages, and every
// auction on this page started after the cursor.
func needsNextPage(page *Page, read int, total int64, cursor int64) (bool, error) {
	if len(page.auctions) == 0 || int64(read) >= total {
		return false, nil
	}
	lowest, err := page.minStart()
	if err != nil {
		return false, err
	}
	return lowest.above(cursor), nil
}

// pageFetch is one page read in the background.
type pageFetch struct {
	done chan struct{}
	page *Page
	err  error
}

// activePages returns the pages a scan needs, starting with first. It reads
// the same pages as Python's sequential loop, and the same errors stop it,
// but it starts reading the pages it expects to need at once, up to
// t.pageConcurrency at a time. A page read ahead that the scan does not need
// is dropped, along with any error it returned.
func (t *Tracker) activePages(ctx context.Context, first *Page, cursor int64) ([]*Page, error) {
	total := first.pageCount()
	pages := []*Page{first}
	fetchCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	fetches := make(map[int]*pageFetch)
	for page := first; ; {
		more, err := needsNextPage(page, len(pages), total, cursor)
		if err != nil {
			return nil, err
		}
		if !more {
			return pages, nil
		}
		next := len(pages)
		last := min(int64(next+t.pagesAhead(first, page, len(pages), cursor)), total)
		for n := next; int64(n) < last; n++ {
			if fetches[n] != nil {
				continue
			}
			fetch := &pageFetch{done: make(chan struct{})}
			fetches[n] = fetch
			wg.Go(func() {
				defer close(fetch.done)
				// Recover runs before close, so the scan sees a panic as
				// this page's error.
				defer safego.Recover(&fetch.err)
				fetch.page, fetch.err = t.source.Active(fetchCtx, n)
			})
		}
		fetch := fetches[next]
		select {
		case <-fetch.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if fetch.err != nil {
			return nil, fetch.err
		}
		if fetch.page.LastUpdated != first.LastUpdated {
			return nil, errSnapshotChanged
		}
		pages = append(pages, fetch.page)
		page = fetch.page
	}
}

// pagesAhead estimates how many more pages the scan needs, from the time
// span the pages read so far cover. It is at least 1 and at most
// t.pageConcurrency. A bad estimate costs only a wasted read or an extra
// round trip, never a different result.
func (t *Tracker) pagesAhead(first, last *Page, read int, cursor int64) int {
	limit := t.pageConcurrency
	if limit <= 1 {
		return 1
	}
	newest, _, okNewest := first.startRange()
	_, oldest, okOldest := last.startRange()
	span := (newest - oldest) / float64(read)
	if !okNewest || !okOldest || !(span > 0) {
		return limit
	}
	needed := math.Ceil((oldest - float64(cursor)) / span)
	if !(needed >= 1) {
		return 1
	}
	return int(min(needed, float64(limit)))
}
